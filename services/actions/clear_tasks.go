// Copyright 2022 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package actions

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	actions_model "gitea.dev/models/actions"
	"gitea.dev/models/db"
	repo_model "gitea.dev/models/repo"
	unit_model "gitea.dev/models/unit"
	"gitea.dev/modules/actions"
	"gitea.dev/modules/git"
	"gitea.dev/modules/log"
	"gitea.dev/modules/logika"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"
	webhook_module "gitea.dev/modules/webhook"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// StopZombieTasks stops tasks in running/cancelling status that haven't been updated for a long time
func StopZombieTasks(ctx context.Context) error {
	return stopTasksByStatuses(ctx, actions_model.FindTaskOptions{
		UpdatedBefore: timeutil.TimeStamp(time.Now().Add(-setting.Actions.ZombieTaskTimeout).Unix()),
	}, actions_model.StatusRunning, actions_model.StatusCancelling)
}

// StopEndlessTasks stops running tasks with continuous updates that don't end for a long time.
// StatusRunning only: the threshold is the task's *start* time, so including StatusCancelling would kill a
// task mid post-cancel cleanup. StopZombieTasks covers a stalled one, keying off the last update instead.
func StopEndlessTasks(ctx context.Context) error {
	return stopTasksByStatuses(ctx, actions_model.FindTaskOptions{
		StartedBefore: timeutil.TimeStamp(time.Now().Add(-setting.Actions.EndlessTaskTimeout).Unix()),
	}, actions_model.StatusRunning)
}

func stopTasksByStatuses(ctx context.Context, opts actions_model.FindTaskOptions, statuses ...actions_model.Status) error {
	for _, status := range statuses {
		optsByStatus := opts
		optsByStatus.Status = status
		if err := stopTasks(ctx, optsByStatus); err != nil {
			return err
		}
	}

	return nil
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

// startConcurrencyGate opens the actions_concurrency_gate span of a job or run asking to start in a concurrency group;
// done closes it with the status it got, how many holders of other runs kept it from running and how many it cancelled.
func startConcurrencyGate(ctx context.Context, scope string, runID, jobID int64, group string) (context.Context, func(status actions_model.Status, cancelled int, err error)) {
	ctx, span := logika.Tracer.Start(ctx, "actions_concurrency_gate", trace.WithAttributes(
		attribute.String("actions_concurrency_scope", scope),
		attribute.Int64("actions_run_id", runID),
		attribute.Int64("actions_job_id", jobID),
		attribute.Bool("actions_concurrency_group_set", group != ""),
	))
	return ctx, func(status actions_model.Status, cancelled int, err error) {
		outcome := "started"
		if err != nil {
			outcome = "failed"
		} else if status == actions_model.StatusBlocked {
			outcome = "blocked"
		}
		span.SetAttributes(
			attribute.String("outcome", outcome),
			attribute.String("actions_concurrency_status", status.String()),
			attribute.Int("actions_concurrency_cancelled", cancelled),
		)
		logika.Fail(span, err)
		span.End()
	}
}

// noteForeignHolders records on the current span how many holders of a concurrency group belong to other runs.
func noteForeignHolders(ctx context.Context, attempts, jobs int) {
	trace.SpanFromContext(ctx).SetAttributes(attribute.Int("actions_concurrency_foreign_holders", attempts+jobs))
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
	foreignAttempts := countFunc(attempts, func(a *actions_model.ActionRunAttempt) bool { return a.ID != job.RunAttemptID })
	foreignJobs := countFunc(jobs, func(j *actions_model.ActionRunJob) bool { return !callerIDs.Contains(j.ID) })
	noteForeignHolders(ctx, foreignAttempts, foreignJobs)
	return foreignAttempts > 0 || foreignJobs > 0, nil
}

// PrepareToStartJobWithConcurrency prepares a job to start by its evaluated concurrency group and cancelling previous jobs if necessary.
// It returns the new status of the job (either StatusBlocked or StatusWaiting), any cancelled jobs, and any error encountered during the process.
func PrepareToStartJobWithConcurrency(ctx context.Context, job *actions_model.ActionRunJob) (_ actions_model.Status, _ []*actions_model.ActionRunJob, err error) {
	ctx, gate := startConcurrencyGate(ctx, "job", job.RunID, job.ID, job.ConcurrencyGroup)
	var cancelled int
	var newStatus actions_model.Status
	defer func() { gate(newStatus, cancelled, err) }()
	// cancel before checking, so the jobs this cancellation finishes no longer hold the group
	jobs, err := actions_model.CancelPreviousJobsByJobConcurrency(ctx, job)
	if err != nil {
		return actions_model.StatusBlocked, nil, fmt.Errorf("CancelPreviousJobsByJobConcurrency: %w", err)
	}

	shouldBlock, err := shouldBlockJobByConcurrency(ctx, job)
	if err != nil {
		return actions_model.StatusBlocked, nil, err
	}

	newStatus, cancelled = util.Iif(shouldBlock, actions_model.StatusBlocked, actions_model.StatusWaiting), len(jobs)
	return newStatus, jobs, nil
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
	foreignAttempts := countFunc(attempts, func(a *actions_model.ActionRunAttempt) bool { return a.RunID != attempt.RunID })
	foreignJobs := countFunc(jobs, func(j *actions_model.ActionRunJob) bool { return j.RunID != attempt.RunID })
	noteForeignHolders(ctx, foreignAttempts, foreignJobs)
	return foreignAttempts > 0 || foreignJobs > 0, nil
}

// PrepareToStartRunWithConcurrency prepares a run attempt to start by its evaluated concurrency group and cancelling previous jobs if necessary.
// It returns the new status of the run attempt (either StatusBlocked or StatusWaiting), any cancelled jobs, and any error encountered during the process.
func PrepareToStartRunWithConcurrency(ctx context.Context, attempt *actions_model.ActionRunAttempt) (_ actions_model.Status, _ []*actions_model.ActionRunJob, err error) {
	ctx, gate := startConcurrencyGate(ctx, "run", attempt.RunID, 0, attempt.ConcurrencyGroup)
	var cancelled int
	var newStatus actions_model.Status
	defer func() { gate(newStatus, cancelled, err) }()
	jobs, err := actions_model.CancelPreviousJobsByRunConcurrency(ctx, attempt)
	if err != nil {
		return actions_model.StatusBlocked, nil, fmt.Errorf("CancelPreviousJobsByRunConcurrency: %w", err)
	}

	shouldBlock, err := shouldBlockRunByConcurrency(ctx, attempt)
	if err != nil {
		return actions_model.StatusBlocked, nil, err
	}

	newStatus, cancelled = util.Iif(shouldBlock, actions_model.StatusBlocked, actions_model.StatusWaiting), len(jobs)
	return newStatus, jobs, nil
}

func stopTasks(ctx context.Context, opts actions_model.FindTaskOptions) (err error) {
	kind := "tasks_endless"
	if opts.UpdatedBefore > 0 {
		kind = "tasks_zombie"
	}
	ctx, done := startCleanup(ctx, kind)
	var found, stopped, failed int
	defer func() { done(found, stopped, failed, err) }()
	tasks, err := db.Find[actions_model.ActionTask](ctx, opts)
	if err != nil {
		return fmt.Errorf("find tasks: %w", err)
	}
	found = len(tasks)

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
			failed++
			slog.ErrorContext(ctx, "actions: stale task not stopped", "task_id", task.ID, "error", err)
			log.Warn("Cannot stop task %v: %v", task.ID, err)
			continue
		}
		stopped++

		remove, err := actions.TransferLogs(ctx, task.LogFilename)
		if err != nil {
			slog.ErrorContext(ctx, "actions: stopped task's logs not archived", "task_id", task.ID, "error", err)
			log.Warn("Cannot transfer logs of task %v: %v", task.ID, err)
			continue
		}
		task.LogInStorage = true
		if err := actions_model.UpdateTask(ctx, task, "log_in_storage"); err != nil {
			slog.ErrorContext(ctx, "actions: stopped task's log flag not stored", "task_id", task.ID, "error", err)
			log.Warn("Cannot update task %v: %v", task.ID, err)
			continue
		}
		remove()
	}

	NotifyWorkflowJobsAndRunsStatusUpdate(ctx, jobs)
	EmitJobsIfReadyByJobs(jobs)

	return nil
}

// CancelAbandonedJobs cancels jobs that have not been picked by any runner for a long time
func CancelAbandonedJobs(ctx context.Context) (err error) {
	ctx, done := startCleanup(ctx, "jobs_abandoned")
	var found, cancelled, failed int
	defer func() { done(found, cancelled, failed, nil) }()
	abandonedJobs, err := db.Find[actions_model.ActionRunJob](ctx, actions_model.FindRunJobOptions{
		Statuses:      []actions_model.Status{actions_model.StatusWaiting, actions_model.StatusBlocked, actions_model.StatusPending},
		UpdatedBefore: timeutil.TimeStampNow().AddDuration(-setting.Actions.AbandonedJobTimeout),
	})
	if err != nil {
		log.Warn("find abandoned jobs: %v", err)
		failed = 1
		return err
	}
	found = len(abandonedJobs)

	updatedJobs, err := actions_model.CancelJobs(ctx, abandonedJobs, false)
	if err != nil {
		slog.ErrorContext(ctx, "actions: abandoned jobs not cancelled", "jobs", found, "error", err)
		log.Warn("cancel abandoned jobs: %v", err)
	}
	cancelled = len(updatedJobs)
	failed = found - cancelled

	NotifyWorkflowJobsAndRunsStatusUpdate(ctx, updatedJobs)
	EmitJobsIfReadyByJobs(updatedJobs)

	return nil
}

func countFunc[T any](items []T, match func(T) bool) int {
	n := 0
	for _, item := range items {
		if match(item) {
			n++
		}
	}
	return n
}
