// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package actions

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	actions_model "gitea.dev/models/actions"
	"gitea.dev/models/db"
	actions_module "gitea.dev/modules/actions"
	"gitea.dev/modules/container"
	"gitea.dev/modules/log"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/storage"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"xorm.io/builder"
)

// Cleanup removes expired actions logs, data, artifacts and used ephemeral runners
func Cleanup(ctx context.Context) (err error) {
	ctx, span := tracer.Start(ctx, "actions_cleanup", trace.WithAttributes(
		attribute.Int64("log_retention_days", setting.Actions.LogRetentionDays),
	))
	defer func() {
		if err == nil {
			// counted apart from the cleanup's own lookups: what its promise says is gone
			now := timeutil.TimeStampNow()
			if n, cerr := db.GetEngine(ctx).Where(builder.Eq{"status": actions_model.ArtifactStatusUploadConfirmed}).
				And(builder.Gt{"expired_unix": 0}).And(builder.Lt{"expired_unix": now}).Count(new(actions_model.ActionArtifact)); cerr == nil {
				span.SetAttributes(attribute.Int64("artifacts_expired_left", n))
			}
			if n, cerr := db.GetEngine(ctx).Where(builder.Eq{"status": actions_model.ArtifactStatusPendingDeletion}).Count(new(actions_model.ActionArtifact)); cerr == nil {
				span.SetAttributes(attribute.Int64("artifacts_pending_delete_left", n))
			}
			if setting.Actions.LogRetentionDays > 0 {
				olderThan := now.AddDuration(-time.Duration(setting.Actions.LogRetentionDays) * 24 * time.Hour)
				if n, cerr := db.GetEngine(ctx).Where(builder.Gt{"stopped": 0}).And(builder.Lt{"stopped": olderThan}).
					And(builder.Eq{"log_expired": false}).Count(new(actions_model.ActionTask)); cerr == nil {
					span.SetAttributes(attribute.Int64("task_logs_expired_left", n))
				}
			}
			if n, cerr := countUsedEphemeralRunners(ctx, 0); cerr == nil {
				span.SetAttributes(attribute.Int64("ephemeral_runners_left", n))
			}
		}
		finishSpan(span, err, util.Iif(err == nil, "done", "failed"))
	}()

	// clean up expired artifacts
	if err := CleanupArtifacts(ctx); err != nil {
		return fmt.Errorf("cleanup artifacts: %w", err)
	}

	// clean up old logs
	if err := CleanupExpiredLogs(ctx); err != nil {
		return fmt.Errorf("cleanup logs: %w", err)
	}

	// clean up old ephemeral runners
	if err := CleanupEphemeralRunners(ctx); err != nil {
		return fmt.Errorf("cleanup old ephemeral runners: %w", err)
	}

	return nil
}

// CleanupArtifacts removes expired add need-deleted artifacts and set records expired status
func CleanupArtifacts(taskCtx context.Context) error {
	if err := cleanExpiredArtifacts(taskCtx); err != nil {
		return err
	}
	return cleanNeedDeleteArtifacts(taskCtx)
}

func cleanExpiredArtifacts(taskCtx context.Context) error {
	artifacts, err := actions_model.ListNeedExpiredArtifacts(taskCtx)
	if err != nil {
		return err
	}
	log.Info("Found %d expired Actions artifacts", len(artifacts))
	span := trace.SpanFromContext(taskCtx)
	expired, failed, filesLeft := 0, 0, 0
	for _, artifact := range artifacts {
		if err := actions_model.SetArtifactExpired(taskCtx, artifact.ID); err != nil {
			log.Error("Cannot set artifact %d expired: %v", artifact.ID, err)
			failed++
			continue
		}
		expired++
		if err := storage.ActionsArtifacts.Delete(artifact.StoragePath); err != nil && !errors.Is(err, os.ErrNotExist) { // minio already treats a missing object as deleted
			log.Error("Cannot delete artifact %d: %v", artifact.ID, err)
			span.RecordError(err)
			filesLeft++
			continue // the row is expired already, so a missing or stuck file must not stop the sweep
		}
		log.Info("Actions artifact %d is deleted (due to expiration)", artifact.ID)
	}
	span.SetAttributes(
		attribute.Int64("artifacts_expired_found", int64(len(artifacts))),
		attribute.Int64("artifacts_expired", int64(expired)),
		attribute.Int64("artifacts_expire_failed", int64(failed)),
		attribute.Int64("artifacts_expired_files_left", int64(filesLeft)),
	)
	return nil
}

// deleteArtifactBatchSize is the batch size of deleting artifacts
const deleteArtifactBatchSize = 100

func cleanNeedDeleteArtifacts(taskCtx context.Context) error {
	deleted, failed := 0, 0
	defer func() {
		trace.SpanFromContext(taskCtx).SetAttributes(
			attribute.Int64("artifacts_deleted", int64(deleted)),
			attribute.Int64("artifacts_delete_failed", int64(failed)),
		)
	}()
	for {
		artifacts, err := actions_model.ListPendingDeleteArtifacts(taskCtx, deleteArtifactBatchSize)
		if err != nil {
			return err
		}
		log.Info("Found %d Actions artifacts pending deletion", len(artifacts))
		for _, artifact := range artifacts {
			if err := actions_model.SetArtifactDeleted(taskCtx, artifact.ID); err != nil {
				log.Error("Cannot set artifact %d deleted: %v", artifact.ID, err)
				failed++
				continue
			}
			deleted++
			if err := storage.ActionsArtifacts.Delete(artifact.StoragePath); err != nil {
				log.Error("Cannot delete artifact %d: %v", artifact.ID, err)
				// go on
			}
			log.Info("Actions artifact %d is deleted (due to pending deletion)", artifact.ID)
		}
		if len(artifacts) < deleteArtifactBatchSize {
			log.Debug("No more Actions artifacts pending deletion")
			break
		}
	}
	return nil
}

const deleteLogBatchSize = 100

func removeTaskLog(ctx context.Context, task *actions_model.ActionTask) {
	if err := actions_module.RemoveLogs(ctx, task.LogInStorage, task.LogFilename); err != nil {
		log.Error("Failed to remove log %s (in storage %v) of task %v: %v", task.LogFilename, task.LogInStorage, task.ID, err)
		// do not return error here, go on
	}
}

// CleanupExpiredLogs removes logs which are older than the configured retention time
func CleanupExpiredLogs(ctx context.Context) error {
	if setting.Actions.LogRetentionDays <= 0 {
		return nil
	}

	olderThan := timeutil.TimeStampNow().AddDuration(-time.Duration(setting.Actions.LogRetentionDays) * 24 * time.Hour)

	count, failed := 0, 0
	defer func() {
		trace.SpanFromContext(ctx).SetAttributes(
			attribute.Int64("task_logs_cutoff_unix", int64(olderThan)),
			attribute.Int("task_logs_batch_size", deleteLogBatchSize),
			attribute.Int64("task_logs_expired", int64(count)),
			attribute.Int64("task_logs_expire_failed", int64(failed)),
		)
	}()
	for {
		tasks, err := actions_model.FindOldTasksToExpire(ctx, olderThan, deleteLogBatchSize)
		if err != nil {
			return fmt.Errorf("find old tasks: %w", err)
		}
		for _, task := range tasks {
			removeTaskLog(ctx, task)
			task.LogIndexes = nil // clear log indexes since it's a heavy field
			task.LogExpired = true
			if err := actions_model.UpdateTask(ctx, task, "log_indexes", "log_expired"); err != nil {
				log.Error("Failed to update task %v: %v", task.ID, err)
				failed++
				// do not return error here, continue to next task
				continue
			}
			count++
			log.Trace("Removed log %s of task %v", task.LogFilename, task.ID)
		}
		if len(tasks) < deleteLogBatchSize {
			break
		}
	}

	log.Info("Removed %d expired Actions logs", count)
	return nil
}

// CleanupEphemeralRunners removes used ephemeral runners which are no longer able to process jobs
func CleanupEphemeralRunners(ctx context.Context) error {
	subQuery := builder.Select("`action_runner`.id").
		From(builder.Select("*").From("`action_runner`"), "`action_runner`"). // mysql needs this redundant subquery
		Join("INNER", "`action_task`", "`action_task`.`runner_id` = `action_runner`.`id`").
		Where(builder.Eq{"`action_runner`.`ephemeral`": true}).
		And(builder.NotIn("`action_task`.`status`", actions_model.StatusWaiting, actions_model.StatusRunning, actions_model.StatusBlocked, actions_model.StatusCancelling))
	b := builder.Delete(builder.In("id", subQuery)).From("`action_runner`")
	res, err := db.GetEngine(ctx).Exec(b)
	if err == nil {
		if n, rerr := res.RowsAffected(); rerr == nil {
			trace.SpanFromContext(ctx).SetAttributes(attribute.Int64("ephemeral_runners_deleted", n))
		}
	}
	return err
}

// countUsedEphemeralRunners counts, apart from the cleanup's own query, the ephemeral runners a cleanup promises to remove:
// those with a finished task, or with any task of repoID when it is set
func countUsedEphemeralRunners(ctx context.Context, repoID int64) (int64, error) {
	taskCond := builder.NotIn("status", actions_model.StatusWaiting, actions_model.StatusRunning, actions_model.StatusBlocked, actions_model.StatusCancelling)
	if repoID > 0 {
		taskCond = builder.Eq{"repo_id": repoID}
	}
	return db.GetEngine(ctx).Where(builder.Eq{"ephemeral": true}).
		And(builder.In("id", builder.Select("runner_id").From("action_task").Where(taskCond))).
		Count(new(actions_model.ActionRunner))
}

// CleanupEphemeralRunnersByPickedTaskOfRepo removes all ephemeral runners that have active/finished tasks on the given repository
func CleanupEphemeralRunnersByPickedTaskOfRepo(ctx context.Context, repoID int64) (err error) {
	ctx, span := tracer.Start(ctx, "actions_ephemeral_runners_cleanup", trace.WithAttributes(attribute.Int64("repo_id", repoID)))
	defer func() {
		if err == nil {
			if left, cerr := countUsedEphemeralRunners(ctx, repoID); cerr == nil {
				span.SetAttributes(attribute.Int64("ephemeral_runners_left", left))
			}
		}
		finishSpan(span, err, util.Iif(err == nil, "done", "failed"))
	}()
	subQuery := builder.Select("`action_runner`.id").
		From(builder.Select("*").From("`action_runner`"), "`action_runner`"). // mysql needs this redundant subquery
		Join("INNER", "`action_task`", "`action_task`.`runner_id` = `action_runner`.`id`").
		Where(builder.And(builder.Eq{"`action_runner`.`ephemeral`": true}, builder.Eq{"`action_task`.`repo_id`": repoID}))
	b := builder.Delete(builder.In("id", subQuery)).From("`action_runner`")
	res, err := db.GetEngine(ctx).Exec(b)
	if err == nil {
		if n, rerr := res.RowsAffected(); rerr == nil {
			span.SetAttributes(attribute.Int64("ephemeral_runners_deleted", n))
		}
	}
	return err
}

// DeleteRun deletes workflow run, including all logs and artifacts.
func DeleteRun(ctx context.Context, run *actions_model.ActionRun) (err error) {
	ctx, span := tracer.Start(ctx, "actions_run_delete", trace.WithAttributes(
		attribute.Int64("run_id", run.ID),
		attribute.Int64("repo_id", run.RepoID),
		attribute.String("run_status_before", run.Status.String()),
	))
	outcome := "failed"
	defer func() {
		if outcome == "deleted" {
			// counted apart from the delete: what still points at the run
			jobsLeft, _ := db.GetEngine(ctx).Where(builder.Eq{"run_id": run.ID}).Count(new(actions_model.ActionRunJob))
			runsLeft, _ := db.GetEngine(ctx).Where(builder.Eq{"id": run.ID}).Count(new(actions_model.ActionRun))
			span.SetAttributes(attribute.Int64("run_jobs_left", jobsLeft), attribute.Int64("runs_left", runsLeft))
		}
		finishSpan(span, err, outcome)
	}()
	if !run.Status.IsDone() {
		// callers guarantee a terminal status, but in production delete it anyway
		setting.PanicInDevOrTesting("DeleteRun called on non-terminal run %d with status %s", run.ID, run.Status)
	}

	repoID := run.RepoID
	span.SetAttributes(attribute.Int64("repo_id", repoID))

	jobs, err := actions_model.GetAllRunJobsByRepoAndRunID(ctx, run.RepoID, run.ID)
	if err != nil {
		return err
	}
	jobIDs := container.FilterSlice(jobs, func(j *actions_model.ActionRunJob) (int64, bool) {
		return j.ID, true
	})
	tasks := make(actions_model.TaskList, 0)
	if len(jobIDs) > 0 {
		if err := db.GetEngine(ctx).Where("repo_id = ?", repoID).In("job_id", jobIDs).Find(&tasks); err != nil {
			return err
		}
	}

	artifacts, err := db.Find[actions_model.ActionArtifact](ctx, actions_model.FindArtifactsOptions{
		RepoID: repoID,
		RunID:  run.ID,
	})
	if err != nil {
		return err
	}

	var recordsToDelete []any

	recordsToDelete = append(recordsToDelete, &actions_model.ActionRun{
		RepoID: repoID,
		ID:     run.ID,
	})
	recordsToDelete = append(recordsToDelete, &actions_model.ActionRunAttempt{
		RepoID: repoID,
		RunID:  run.ID,
	})
	recordsToDelete = append(recordsToDelete, &actions_model.ActionRunJob{
		RepoID: repoID,
		RunID:  run.ID,
	})
	for _, tas := range tasks {
		recordsToDelete = append(recordsToDelete, &actions_model.ActionTask{
			RepoID: repoID,
			ID:     tas.ID,
		})
		recordsToDelete = append(recordsToDelete, &actions_model.ActionTaskStep{
			RepoID: repoID,
			TaskID: tas.ID,
		})
		recordsToDelete = append(recordsToDelete, &actions_model.ActionTaskOutput{
			TaskID: tas.ID,
		})
	}
	recordsToDelete = append(recordsToDelete, &actions_model.ActionArtifact{
		RepoID: repoID,
		RunID:  run.ID,
	})
	recordsToDelete = append(recordsToDelete, &actions_model.ActionRunJobSummary{
		RepoID: repoID,
		RunID:  run.ID,
	})

	if err := db.WithTx(ctx, func(ctx context.Context) error {
		// TODO: Deleting task records could break current ephemeral runner implementation. This is a temporary workaround suggested by ChristopherHX.
		// Since you delete potentially the only task an ephemeral runner has ever run, please delete the affected runners first.
		// one of
		//    call cleanup ephemeral runners first
		//    delete affected ephemeral runners
		//    I would make ephemeral runners fully delete directly before formally finishing the task
		//
		// See also: https://github.com/go-gitea/gitea/pull/34337#issuecomment-2862222788
		if err := CleanupEphemeralRunners(ctx); err != nil {
			return err
		}
		return db.DeleteBeans(ctx, recordsToDelete...)
	}); err != nil {
		return err
	}

	outcome = "deleted"
	span.SetAttributes(
		attribute.Int64("run_jobs_deleted", int64(len(jobs))),
		attribute.Int64("run_tasks_deleted", int64(len(tasks))),
		attribute.Int64("run_artifacts_deleted", int64(len(artifacts))),
	)
	actions_model.UpdateRepoRunsNumbers(ctx, repoID)

	// Delete files on storage
	for _, tas := range tasks {
		removeTaskLog(ctx, tas)
	}
	for _, art := range artifacts {
		if err := storage.ActionsArtifacts.Delete(art.StoragePath); err != nil {
			// don't return any error since the database records have been deleted
			log.Error("remove artifact file %q: %v", art.StoragePath, err)
		}
	}

	return nil
}

var cleanupOldRunsBatchSize = 50

// CleanupOldRuns deletes completed runs older than RUN_RETENTION_DAYS, along with everything under them.
func CleanupOldRuns(ctx context.Context) (err error) {
	ctx, span := tracer.Start(ctx, "actions_runs_cleanup", trace.WithAttributes(
		attribute.Int64("run_retention_days", setting.Actions.RunRetentionDays),
	))
	outcome := "failed"
	defer func() { finishSpan(span, err, outcome) }()
	if setting.Actions.RunRetentionDays <= 0 {
		outcome = "skipped_retention_off"
		return nil
	}

	olderThan := timeutil.TimeStampNow().AddDuration(-time.Duration(setting.Actions.RunRetentionDays) * 24 * time.Hour)

	doneStatuses := []actions_model.Status{
		actions_model.StatusSuccess,
		actions_model.StatusFailure,
		actions_model.StatusCancelled,
		actions_model.StatusSkipped,
	}

	total, err := cleanupOldRuns(ctx, olderThan, doneStatuses, DeleteRun)
	span.SetAttributes(attribute.Int64("runs_deleted", int64(total)))
	if err != nil {
		return err
	}
	// counted apart from the cleanup's lookup: finished runs created before the cutoff that remain
	left, err := db.GetEngine(ctx).Where(builder.Lt{"created": olderThan}).
		And(builder.In("status", actions_model.StatusSuccess, actions_model.StatusFailure, actions_model.StatusCancelled, actions_model.StatusSkipped)).
		Count(new(actions_model.ActionRun))
	if err != nil {
		return err
	}
	span.SetAttributes(attribute.Int64("runs_expired_left", left))
	outcome = "done"

	log.Info("Deleted %d old Actions runs before %s", total, olderThan.Format(time.RFC3339))
	return nil
}

func cleanupOldRuns(ctx context.Context, olderThan timeutil.TimeStamp, doneStatuses []actions_model.Status, deleteRun func(context.Context, *actions_model.ActionRun) error) (int, error) {
	statusNames := make([]string, 0, len(doneStatuses))
	for _, st := range doneStatuses {
		statusNames = append(statusNames, st.String())
	}
	span := trace.SpanFromContext(ctx)
	span.SetAttributes(
		attribute.Int64("runs_cutoff_unix", int64(olderThan)),
		attribute.StringSlice("runs_done_statuses", statusNames),
		attribute.Int("runs_batch_size", cleanupOldRunsBatchSize),
	)
	total := 0
	failed := container.Set[int64]{} // skipping these stops the outer loop refetching them forever
	defer func() { span.SetAttributes(attribute.Int("runs_delete_failed", len(failed))) }()
	for {
		runs, err := actions_model.FindOldestRuns(ctx, doneStatuses, olderThan, cleanupOldRunsBatchSize)
		if err != nil {
			return total, fmt.Errorf("FindOldestRuns: %w", err)
		}

		realDeleted := 0
		for _, run := range runs {
			if failed.Contains(run.ID) {
				continue
			}
			if err := deleteRun(ctx, run); err != nil {
				span.RecordError(err)
				span.SetStatus(codes.Error, err.Error())
				setting.PanicInDevOrTesting("failed to delete old action run %d: %v", run.ID, err)
				failed.Add(run.ID)
				continue
			}
			total++
			realDeleted++
			log.Trace("Deleted old action run %d (created at %s)", run.ID, run.Created.AsTime())
		}

		if realDeleted == 0 {
			if len(runs) != 0 {
				log.Error("Too many actions runs are unable to delete, please figure out and fix the failures")
			}
			break
		}
	}
	return total, nil
}
