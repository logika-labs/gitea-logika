// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package actions

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	actions_model "gitea.dev/models/actions"
	"gitea.dev/models/db"
	actions_module "gitea.dev/modules/actions"
	"gitea.dev/modules/container"
	"gitea.dev/modules/log"
	"gitea.dev/modules/logika"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/storage"
	"gitea.dev/modules/timeutil"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"xorm.io/builder"
)

// startCleanup opens the actions_cleanup span of one kind of cleanup; done closes it with what was found, cleaned and failed.
func startCleanup(ctx context.Context, kind string) (context.Context, func(found, cleaned, failed int, err error)) {
	ctx, span := logika.Tracer.Start(ctx, "actions_cleanup", trace.WithAttributes(attribute.String("actions_cleanup_kind", kind)))
	return ctx, func(found, cleaned, failed int, err error) {
		outcome := "cleaned"
		switch {
		case err != nil:
			outcome = "failed"
		case failed > 0:
			outcome = "partial"
		case found == 0:
			outcome = "nothing_to_clean"
		}
		span.SetAttributes(
			attribute.String("outcome", outcome),
			attribute.Int("actions_cleanup_found", found),
			attribute.Int("actions_cleanup_cleaned", cleaned),
			attribute.Int("actions_cleanup_failed", failed),
		)
		logika.Fail(span, err)
		span.End()
	}
}

// Cleanup removes expired actions logs, data, artifacts and used ephemeral runners
func Cleanup(ctx context.Context) error {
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

func cleanExpiredArtifacts(taskCtx context.Context) (err error) {
	taskCtx, done := startCleanup(taskCtx, "artifacts_expired")
	var found, cleaned, failed int
	defer func() { done(found, cleaned, failed, err) }()
	artifacts, err := actions_model.ListNeedExpiredArtifacts(taskCtx)
	if err != nil {
		return err
	}
	found = len(artifacts)
	log.Info("Found %d expired Actions artifacts", len(artifacts))
	for _, artifact := range artifacts {
		if err := actions_model.SetArtifactExpired(taskCtx, artifact.ID); err != nil {
			failed++
			slog.ErrorContext(taskCtx, "actions: artifact not marked expired", "artifact_id", artifact.ID, "error", err)
			log.Error("Cannot set artifact %d expired: %v", artifact.ID, err)
			continue
		}
		if err := storage.ActionsArtifacts.Delete(artifact.StoragePath); err != nil {
			failed++
			slog.ErrorContext(taskCtx, "actions: expired artifact file not removed", "artifact_id", artifact.ID, "error", err)
			log.Error("Cannot delete artifact %d: %v", artifact.ID, err)
			// go on
			continue
		}
		cleaned++
		log.Info("Actions artifact %d is deleted (due to expiration)", artifact.ID)
	}
	return nil
}

// deleteArtifactBatchSize is the batch size of deleting artifacts
const deleteArtifactBatchSize = 100

func cleanNeedDeleteArtifacts(taskCtx context.Context) (err error) {
	taskCtx, done := startCleanup(taskCtx, "artifacts_pending_delete")
	var found, cleaned, failed int
	defer func() { done(found, cleaned, failed, err) }()
	for {
		artifacts, err := actions_model.ListPendingDeleteArtifacts(taskCtx, deleteArtifactBatchSize)
		if err != nil {
			return err
		}
		found += len(artifacts)
		log.Info("Found %d Actions artifacts pending deletion", len(artifacts))
		for _, artifact := range artifacts {
			if err := actions_model.SetArtifactDeleted(taskCtx, artifact.ID); err != nil {
				failed++
				slog.ErrorContext(taskCtx, "actions: artifact not marked deleted", "artifact_id", artifact.ID, "error", err)
				log.Error("Cannot set artifact %d deleted: %v", artifact.ID, err)
				continue
			}
			if err := storage.ActionsArtifacts.Delete(artifact.StoragePath); err != nil {
				failed++
				slog.ErrorContext(taskCtx, "actions: deleted artifact file not removed", "artifact_id", artifact.ID, "error", err)
				log.Error("Cannot delete artifact %d: %v", artifact.ID, err)
				// go on
				continue
			}
			cleaned++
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

func removeTaskLog(ctx context.Context, task *actions_model.ActionTask) (ok bool) {
	if err := actions_module.RemoveLogs(ctx, task.LogInStorage, task.LogFilename); err != nil {
		slog.ErrorContext(ctx, "actions: task log not removed", "task_id", task.ID, "error", err)
		log.Error("Failed to remove log %s (in storage %v) of task %v: %v", task.LogFilename, task.LogInStorage, task.ID, err)
		// do not return error here, go on
		return false
	}
	return true
}

// CleanupExpiredLogs removes logs which are older than the configured retention time
func CleanupExpiredLogs(ctx context.Context) (err error) {
	if setting.Actions.LogRetentionDays <= 0 {
		return nil
	}
	ctx, done := startCleanup(ctx, "logs_expired")
	var found, failed int
	count := 0
	defer func() { done(found, count, failed, err) }()

	olderThan := timeutil.TimeStampNow().AddDuration(-time.Duration(setting.Actions.LogRetentionDays) * 24 * time.Hour)

	for {
		tasks, err := actions_model.FindOldTasksToExpire(ctx, olderThan, deleteLogBatchSize)
		if err != nil {
			return fmt.Errorf("find old tasks: %w", err)
		}
		found += len(tasks)
		for _, task := range tasks {
			removeTaskLog(ctx, task)
			task.LogIndexes = nil // clear log indexes since it's a heavy field
			task.LogExpired = true
			if err := actions_model.UpdateTask(ctx, task, "log_indexes", "log_expired"); err != nil {
				failed++
				slog.ErrorContext(ctx, "actions: expired task log not marked", "task_id", task.ID, "error", err)
				log.Error("Failed to update task %v: %v", task.ID, err)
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
func CleanupEphemeralRunners(ctx context.Context) (err error) {
	ctx, span := logika.Tracer.Start(ctx, "actions_cleanup", trace.WithAttributes(attribute.String("actions_cleanup_kind", "ephemeral_runners")))
	var removed int64
	defer func() {
		outcome := "cleaned"
		if err != nil {
			outcome = "failed"
		} else if removed == 0 {
			outcome = "nothing_to_clean"
		}
		span.SetAttributes(
			attribute.String("outcome", outcome),
			attribute.Int64("actions_cleanup_found", removed),
			attribute.Int64("actions_cleanup_cleaned", removed),
			attribute.Int("actions_cleanup_failed", 0),
		)
		logika.Fail(span, err)
		span.End()
	}()
	subQuery := builder.Select("`action_runner`.id").
		From(builder.Select("*").From("`action_runner`"), "`action_runner`"). // mysql needs this redundant subquery
		Join("INNER", "`action_task`", "`action_task`.`runner_id` = `action_runner`.`id`").
		Where(builder.Eq{"`action_runner`.`ephemeral`": true}).
		And(builder.NotIn("`action_task`.`status`", actions_model.StatusWaiting, actions_model.StatusRunning, actions_model.StatusBlocked, actions_model.StatusCancelling))
	b := builder.Delete(builder.In("id", subQuery)).From("`action_runner`")
	res, err := db.GetEngine(ctx).Exec(b)
	if err == nil {
		removed, _ = res.RowsAffected()
	}
	return err
}

// CleanupEphemeralRunnersByPickedTaskOfRepo removes all ephemeral runners that have active/finished tasks on the given repository
func CleanupEphemeralRunnersByPickedTaskOfRepo(ctx context.Context, repoID int64) error {
	subQuery := builder.Select("`action_runner`.id").
		From(builder.Select("*").From("`action_runner`"), "`action_runner`"). // mysql needs this redundant subquery
		Join("INNER", "`action_task`", "`action_task`.`runner_id` = `action_runner`.`id`").
		Where(builder.And(builder.Eq{"`action_runner`.`ephemeral`": true}, builder.Eq{"`action_task`.`repo_id`": repoID}))
	b := builder.Delete(builder.In("id", subQuery)).From("`action_runner`")
	_, err := db.GetEngine(ctx).Exec(b)
	return err
}

// DeleteRun deletes workflow run, including all logs and artifacts.
func DeleteRun(ctx context.Context, run *actions_model.ActionRun) (err error) {
	ctx, span := logika.Tracer.Start(ctx, "actions_run_delete", trace.WithAttributes(
		attribute.Int64("actions_run_id", run.ID),
		attribute.Int64("repo_id", run.RepoID),
		attribute.String("actions_run_status_before", run.Status.String()),
	))
	var logFilesFailed, artifactFilesFailed int
	deleted := false
	defer func() {
		outcome := "deleted"
		if err != nil {
			outcome = "failed"
		}
		span.SetAttributes(
			attribute.String("outcome", outcome),
			attribute.Int("actions_run_log_files_failed", logFilesFailed),
			attribute.Int("actions_run_artifact_files_failed", artifactFilesFailed),
		)
		if deleted {
			remaining := countRunRecords(ctx, run)
			span.SetAttributes(
				attribute.Int64("actions_run_rows_remaining", remaining.runs),
				attribute.Int64("actions_run_jobs_remaining", remaining.jobs),
				attribute.Int64("actions_run_artifacts_remaining", remaining.artifacts),
			)
		}
		logika.Fail(span, err)
		span.End()
	}()

	if !run.Status.IsDone() {
		// callers guarantee a terminal status, but in production delete it anyway
		setting.PanicInDevOrTesting("DeleteRun called on non-terminal run %d with status %s", run.ID, run.Status)
	}

	repoID := run.RepoID

	jobs, err := actions_model.GetAllRunJobsByRepoAndRunID(ctx, run.RepoID, run.ID)
	if err != nil {
		return err
	}
	span.SetAttributes(attribute.Int("actions_run_jobs_before", len(jobs)))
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

	span.SetAttributes(attribute.Int("actions_run_tasks_before", len(tasks)), attribute.Int("actions_run_artifacts_before", len(artifacts)))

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

	deleted = true
	actions_model.UpdateRepoRunsNumbers(ctx, repoID)

	// Delete files on storage
	for _, tas := range tasks {
		if !removeTaskLog(ctx, tas) {
			logFilesFailed++
		}
	}
	for _, art := range artifacts {
		if err := storage.ActionsArtifacts.Delete(art.StoragePath); err != nil {
			artifactFilesFailed++
			slog.ErrorContext(ctx, "actions: artifact file of a deleted run not removed", "artifact_id", art.ID, "error", err)
			// don't return any error since the database records have been deleted
			log.Error("remove artifact file %q: %v", art.StoragePath, err)
		}
	}

	return nil
}

type runRecordCounts struct{ runs, jobs, artifacts int64 }

// countRunRecords counts what the database still holds for a deleted run, -1 for what could not be counted.
func countRunRecords(ctx context.Context, run *actions_model.ActionRun) (counts runRecordCounts) {
	e := db.GetEngine(ctx)
	var err error
	if counts.runs, err = e.Where("repo_id = ? AND id = ?", run.RepoID, run.ID).Count(new(actions_model.ActionRun)); err != nil {
		counts.runs = -1
	}
	if counts.jobs, err = e.Where("repo_id = ? AND run_id = ?", run.RepoID, run.ID).Count(new(actions_model.ActionRunJob)); err != nil {
		counts.jobs = -1
	}
	if counts.artifacts, err = e.Where("repo_id = ? AND run_id = ?", run.RepoID, run.ID).Count(new(actions_model.ActionArtifact)); err != nil {
		counts.artifacts = -1
	}
	return counts
}

var cleanupOldRunsBatchSize = 50

// CleanupOldRuns deletes completed runs older than RUN_RETENTION_DAYS, along with everything under them.
func CleanupOldRuns(ctx context.Context) (err error) {
	if setting.Actions.RunRetentionDays <= 0 {
		return nil
	}
	ctx, done := startCleanup(ctx, "runs_old")
	var found, cleaned, failed int
	defer func() { done(found, cleaned, failed, err) }()

	olderThan := timeutil.TimeStampNow().AddDuration(-time.Duration(setting.Actions.RunRetentionDays) * 24 * time.Hour)

	doneStatuses := []actions_model.Status{
		actions_model.StatusSuccess,
		actions_model.StatusFailure,
		actions_model.StatusCancelled,
		actions_model.StatusSkipped,
	}

	countedDelete := func(ctx context.Context, run *actions_model.ActionRun) error {
		err := DeleteRun(ctx, run)
		if err != nil {
			failed++
		}
		return err
	}
	total, err := cleanupOldRuns(ctx, olderThan, doneStatuses, countedDelete)
	found, cleaned = total+failed, total
	if err != nil {
		return err
	}

	log.Info("Deleted %d old Actions runs before %s", total, olderThan.Format(time.RFC3339))
	return nil
}

func cleanupOldRuns(ctx context.Context, olderThan timeutil.TimeStamp, doneStatuses []actions_model.Status, deleteRun func(context.Context, *actions_model.ActionRun) error) (int, error) {
	total := 0
	failed := container.Set[int64]{} // skipping these stops the outer loop refetching them forever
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
				slog.ErrorContext(ctx, "actions: old run not deleted", "run_id", run.ID, "error", err)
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
