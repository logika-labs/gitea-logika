// Copyright 2022 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package actions

import (
	"context"
	"fmt"
	"slices"
	"time"

	actions_model "gitea.dev/models/actions"
	"gitea.dev/models/db"
	repo_model "gitea.dev/models/repo"
	unit_model "gitea.dev/models/unit"
	"gitea.dev/modules/actions"
	"gitea.dev/modules/git"
	"gitea.dev/modules/log"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"
	webhook_module "gitea.dev/modules/webhook"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// StopZombieTasks stops tasks in running/cancelling status that haven't been updated for a long time
func StopZombieTasks(ctx context.Context) (err error) {
	ctx, span := tracer.Start(ctx, "actions_tasks_stop", trace.WithAttributes(
		attribute.String("stop_reason", "zombie"),
		attribute.Int64("stale_threshold_seconds", int64(setting.Actions.ZombieTaskTimeout.Seconds())),
	))
	var stats taskStopStats
	defer func() { finishSpan(span, err, stopOutcome(stats, err)) }()
	stats, err = stopTasksByStatuses(ctx, actions_model.FindTaskOptions{
		UpdatedBefore: timeutil.TimeStamp(time.Now().Add(-setting.Actions.ZombieTaskTimeout).Unix()),
	}, actions_model.StatusRunning, actions_model.StatusCancelling)
	return err
}

// StopEndlessTasks stops running tasks with continuous updates that don't end for a long time.
// StatusRunning only: the threshold is the task's *start* time, so including StatusCancelling would kill a
// task mid post-cancel cleanup. StopZombieTasks covers a stalled one, keying off the last update instead.
func StopEndlessTasks(ctx context.Context) (err error) {
	ctx, span := tracer.Start(ctx, "actions_tasks_stop", trace.WithAttributes(
		attribute.String("stop_reason", "endless"),
		attribute.Int64("stale_threshold_seconds", int64(setting.Actions.EndlessTaskTimeout.Seconds())),
	))
	var stats taskStopStats
	defer func() { finishSpan(span, err, stopOutcome(stats, err)) }()
	stats, err = stopTasksByStatuses(ctx, actions_model.FindTaskOptions{
		StartedBefore: timeutil.TimeStamp(time.Now().Add(-setting.Actions.EndlessTaskTimeout).Unix()),
	}, actions_model.StatusRunning)
	return err
}

func stopOutcome(stats taskStopStats, err error) string {
	switch {
	case err != nil:
		return "failed"
	case stats.stopFailed > 0 || stats.logFailed > 0:
		return "partial"
	}
	return "done"
}

type taskStopStats struct {
	found, stopped, stopFailed, logFailed int
	minAge                                int64
}

func stopTasksByStatuses(ctx context.Context, opts actions_model.FindTaskOptions, statuses ...actions_model.Status) (total taskStopStats, _ error) {
	total.minAge = -1
	defer func() {
		trace.SpanFromContext(ctx).SetAttributes(
			attribute.Int64("tasks_found", int64(total.found)),
			attribute.Int64("tasks_found_min_age_seconds", total.minAge),
			attribute.Int64("tasks_stopped", int64(total.stopped)),
			attribute.Int64("tasks_stop_failed", int64(total.stopFailed)),
			attribute.Int64("task_logs_transfer_failed", int64(total.logFailed)),
		)
	}()
	for _, status := range statuses {
		optsByStatus := opts
		optsByStatus.Status = status
		stats, err := stopTasks(ctx, optsByStatus)
		total.found, total.stopped, total.stopFailed, total.logFailed = total.found+stats.found, total.stopped+stats.stopped, total.stopFailed+stats.stopFailed, total.logFailed+stats.logFailed
		if stats.minAge >= 0 && (total.minAge < 0 || stats.minAge < total.minAge) {
			total.minAge = stats.minAge
		}
		if err != nil {
			return total, err
		}
	}

	return total, nil
}

func CancelPreviousJobs(ctx context.Context, repoID int64, ref, workflowID string, event webhook_module.HookEventType) error {
	jobs, err := actions_model.CancelPreviousJobs(ctx, repoID, ref, workflowID, event)
	NotifyWorkflowJobsAndRunsStatusUpdate(ctx, jobs)
	EmitJobsIfReadyByJobs(jobs)
	return err
}

func CleanRepoScheduleTasks(ctx context.Context, repo *repo_model.Repository) error {
	jobs, err := actions_model.CleanRepoScheduleTasks(ctx, repo)
	NotifyWorkflowJobsAndRunsStatusUpdate(ctx, jobs)
	EmitJobsIfReadyByJobs(jobs)
	return err
}

// SwitchSchedulesToDefaultBranch cancels the running schedule runs of the old default branch
// and replaces the schedules with the ones on the current default branch
func SwitchSchedulesToDefaultBranch(ctx context.Context, repo *repo_model.Repository, oldDefaultBranch string) {
	if err := actions_model.DeleteScheduleTaskByRepo(ctx, repo.ID); err != nil {
		log.Error("DeleteScheduleTaskByRepo: %v", err)
	}
	if err := CancelPreviousJobs(ctx, repo.ID, git.RefNameFromBranch(oldDefaultBranch).String(), "", webhook_module.HookEventSchedule); err != nil {
		log.Error("CancelPreviousJobs: %v", err)
	}
	if repo.UnitEnabled(ctx, unit_model.TypeActions) {
		if err := DetectAndHandleSchedules(ctx, repo); err != nil {
			log.Error("DetectAndHandleSchedules: %v", err)
		}
	}
}

func shouldBlockJobByConcurrency(ctx context.Context, job *actions_model.ActionRunJob) (bool, error) {
	if job.RawConcurrency != "" && !job.IsConcurrencyEvaluated {
		// when the job depends on other jobs, we cannot evaluate its concurrency, so it should be blocked and will be evaluated again when its dependencies are done
		return true, nil
	}

	if job.ConcurrencyGroup == "" {
		return false, nil
	}

	attempts, jobs, err := actions_model.GetConcurrencyHolders(ctx, job.RepoID, job.ConcurrencyGroup)
	if err != nil {
		return false, fmt.Errorf("GetConcurrencyHolders: %w", err)
	}
	callerIDs, err := actions_model.GetAncestorCallerIDs(ctx, job)
	if err != nil {
		return false, err
	}
	// the job's own attempt and callers may declare the same group, they must not block their own job
	return slices.ContainsFunc(attempts, func(a *actions_model.ActionRunAttempt) bool { return a.ID != job.RunAttemptID }) ||
		slices.ContainsFunc(jobs, func(j *actions_model.ActionRunJob) bool { return !callerIDs.Contains(j.ID) }), nil
}

// PrepareToStartJobWithConcurrency prepares a job to start by its evaluated concurrency group and cancelling previous jobs if necessary.
// It returns the new status of the job (either StatusBlocked or StatusWaiting), any cancelled jobs, and any error encountered during the process.
func PrepareToStartJobWithConcurrency(ctx context.Context, job *actions_model.ActionRunJob) (actions_model.Status, []*actions_model.ActionRunJob, error) {
	// cancel before checking, so the jobs this cancellation finishes no longer hold the group
	jobs, err := actions_model.CancelPreviousJobsByJobConcurrency(ctx, job)
	if err != nil {
		return actions_model.StatusBlocked, nil, fmt.Errorf("CancelPreviousJobsByJobConcurrency: %w", err)
	}

	shouldBlock, err := shouldBlockJobByConcurrency(ctx, job)
	if err != nil {
		return actions_model.StatusBlocked, nil, err
	}

	return util.Iif(shouldBlock, actions_model.StatusBlocked, actions_model.StatusWaiting), jobs, nil
}

func shouldBlockRunByConcurrency(ctx context.Context, attempt *actions_model.ActionRunAttempt) (bool, error) {
	if attempt.ConcurrencyGroup == "" {
		return false, nil
	}

	attempts, jobs, err := actions_model.GetConcurrencyHolders(ctx, attempt.RepoID, attempt.ConcurrencyGroup)
	if err != nil {
		return false, fmt.Errorf("find concurrent runs and jobs: %w", err)
	}
	// the run's own attempt and jobs may declare the same group, they must not block their own run
	return slices.ContainsFunc(attempts, func(a *actions_model.ActionRunAttempt) bool { return a.RunID != attempt.RunID }) ||
		slices.ContainsFunc(jobs, func(j *actions_model.ActionRunJob) bool { return j.RunID != attempt.RunID }), nil
}

// PrepareToStartRunWithConcurrency prepares a run attempt to start by its evaluated concurrency group and cancelling previous jobs if necessary.
// It returns the new status of the run attempt (either StatusBlocked or StatusWaiting), any cancelled jobs, and any error encountered during the process.
func PrepareToStartRunWithConcurrency(ctx context.Context, attempt *actions_model.ActionRunAttempt) (actions_model.Status, []*actions_model.ActionRunJob, error) {
	jobs, err := actions_model.CancelPreviousJobsByRunConcurrency(ctx, attempt)
	if err != nil {
		return actions_model.StatusBlocked, nil, fmt.Errorf("CancelPreviousJobsByRunConcurrency: %w", err)
	}

	shouldBlock, err := shouldBlockRunByConcurrency(ctx, attempt)
	if err != nil {
		return actions_model.StatusBlocked, nil, err
	}

	return util.Iif(shouldBlock, actions_model.StatusBlocked, actions_model.StatusWaiting), jobs, nil
}

func stopTasks(ctx context.Context, opts actions_model.FindTaskOptions) (stats taskStopStats, _ error) {
	stats.minAge = -1
	trace.SpanFromContext(ctx).SetAttributes(attribute.Int64("tasks_cutoff_unix", int64(max(opts.UpdatedBefore, opts.StartedBefore))))
	tasks, err := db.Find[actions_model.ActionTask](ctx, opts)
	if err != nil {
		return stats, fmt.Errorf("find tasks: %w", err)
	}
	stats.found = len(tasks)

	// the age of the most recent task found, by the field the reason promises (last update or start)
	now := timeutil.TimeStampNow()
	for _, task := range tasks {
		age := int64(now - task.Updated)
		if opts.StartedBefore > 0 {
			age = int64(now - task.Started)
		}
		if stats.minAge < 0 || age < stats.minAge {
			stats.minAge = age
		}
	}

	jobs := make([]*actions_model.ActionRunJob, 0, len(tasks))
	for _, task := range tasks {
		if err := db.WithTx(ctx, func(ctx context.Context) error {
			stopStatus := actions_model.StatusFailure
			if task.Status == actions_model.StatusCancelling {
				stopStatus = actions_model.StatusCancelled
			}
			if err := actions_model.StopTask(ctx, task.ID, stopStatus); err != nil {
				return err
			}
			if err := task.LoadJob(ctx); err != nil {
				return err
			}
			jobs = append(jobs, task.Job)
			return nil
		}); err != nil {
			log.Warn("Cannot stop task %v: %v", task.ID, err)
			stats.stopFailed++
			trace.SpanFromContext(ctx).RecordError(err)
			continue
		}
		stats.stopped++

		remove, err := actions.TransferLogs(ctx, task.LogFilename)
		if err != nil {
			log.Warn("Cannot transfer logs of task %v: %v", task.ID, err)
			stats.logFailed++
			trace.SpanFromContext(ctx).RecordError(err)
			continue
		}
		task.LogInStorage = true
		if err := actions_model.UpdateTask(ctx, task, "log_in_storage"); err != nil {
			log.Warn("Cannot update task %v: %v", task.ID, err)
			stats.logFailed++
			trace.SpanFromContext(ctx).RecordError(err)
			continue
		}
		remove()
	}

	NotifyWorkflowJobsAndRunsStatusUpdate(ctx, jobs)
	EmitJobsIfReadyByJobs(jobs)

	return stats, nil
}

// CancelAbandonedJobs cancels jobs that have not been picked by any runner for a long time
func CancelAbandonedJobs(ctx context.Context) (err error) {
	ctx, span := tracer.Start(ctx, "actions_jobs_abandon", trace.WithAttributes(
		attribute.Int64("stale_threshold_seconds", int64(setting.Actions.AbandonedJobTimeout.Seconds())),
	))
	outcome := "failed"
	defer func() { finishSpan(span, err, outcome) }()
	abandonedJobs, err := db.Find[actions_model.ActionRunJob](ctx, actions_model.FindRunJobOptions{
		Statuses:      []actions_model.Status{actions_model.StatusWaiting, actions_model.StatusBlocked, actions_model.StatusPending},
		UpdatedBefore: timeutil.TimeStampNow().AddDuration(-setting.Actions.AbandonedJobTimeout),
	})
	if err != nil {
		log.Warn("find abandoned jobs: %v", err)
		return err
	}
	now := timeutil.TimeStampNow()
	minAge, foundDone := int64(-1), 0
	for _, job := range abandonedJobs {
		if age := int64(now - job.Updated); minAge < 0 || age < minAge {
			minAge = age
		}
		if job.Status.IsDone() || job.Status == actions_model.StatusRunning {
			foundDone++
		}
	}

	updatedJobs, cancelErr := actions_model.CancelJobs(ctx, abandonedJobs, false)
	span.SetAttributes(
		attribute.Int64("jobs_found", int64(len(abandonedJobs))),
		attribute.Int64("jobs_found_min_age_seconds", minAge),
		attribute.Int64("jobs_found_started_or_done", int64(foundDone)),
		attribute.Int64("jobs_cancelled", int64(len(updatedJobs))),
	)
	outcome = "done"
	if cancelErr != nil {
		log.Warn("cancel abandoned jobs: %v", cancelErr)
		outcome = "partial"
		span.RecordError(cancelErr)
		span.SetStatus(codes.Error, cancelErr.Error())
	}

	NotifyWorkflowJobsAndRunsStatusUpdate(ctx, updatedJobs)
	EmitJobsIfReadyByJobs(updatedJobs)

	return nil
}
