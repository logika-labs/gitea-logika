// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package actions

import (
	"context"
	"fmt"

	"gitea.dev/actionslib/pkg/expreval"
	actions_model "gitea.dev/models/actions"
	"gitea.dev/models/db"
	"gitea.dev/modules/actions/jobparser"
	"gitea.dev/modules/log"
	"gitea.dev/modules/logika"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// CancelRun cancels a run's cancellable jobs and returns the run's post-cancellation state.
// A runner that supports it gets to run its post-cancel cleanup before the job reaches its final status.
func CancelRun(ctx context.Context, run *actions_model.ActionRun, jobs []*actions_model.ActionRunJob) (*actions_model.ActionRun, error) {
	return cancelRun(ctx, run, jobs, false)
}

// ForceCancelRun cancels a run like CancelRun, but does not wait for the runners to acknowledge it:
// the jobs are marked cancelled at once and whatever a runner reports for them afterwards is discarded.
func ForceCancelRun(ctx context.Context, run *actions_model.ActionRun, jobs []*actions_model.ActionRunJob) (*actions_model.ActionRun, error) {
	return cancelRun(ctx, run, jobs, true)
}

func cancelRun(ctx context.Context, run *actions_model.ActionRun, jobs []*actions_model.ActionRunJob, force bool) (_ *actions_model.ActionRun, err error) {
	ctx, span := logika.Tracer.Start(ctx, "actions_run_cancel", trace.WithAttributes(
		attribute.Int64("actions_run_id", run.ID),
		attribute.Int64("repo_id", run.RepoID),
		attribute.Bool("actions_force", force),
		attribute.String("actions_run_status_before", run.Status.String()),
		attribute.Int("actions_jobs_given", len(jobs)),
	))
	var updatedJobs []*actions_model.ActionRunJob
	var statusAfter string
	jobsActiveAfter := -1
	defer func() {
		outcome := "cancelled"
		if len(updatedJobs) == 0 {
			outcome = "nothing_to_cancel"
		}
		if err != nil {
			outcome = "failed"
		}
		span.SetAttributes(
			attribute.String("outcome", outcome),
			attribute.Int("actions_jobs_cancelled", len(updatedJobs)),
			attribute.String("actions_run_status_after", statusAfter),
			attribute.Int("actions_jobs_given_still_active", jobsActiveAfter),
		)
		logika.Fail(span, err)
		span.End()
	}()
	if err = db.WithTx(ctx, func(ctx context.Context) (err error) {
		updatedJobs, err = actions_model.CancelJobs(ctx, cancellableJobs(run, jobs, force), force)
		if err != nil {
			return fmt.Errorf("CancelJobs: %w", err)
		}
		if len(updatedJobs) > 0 {
			return nil // a job update already refreshed the run
		}
		return actions_model.SettleRunAfterCancel(ctx, run)
	}); err != nil {
		return nil, err
	}

	// updatedJobs, not jobs: cancelOneJob re-reads the cancelled rows, the input ones still carry their pre-cancel status
	CreateCommitStatusForRunJobs(ctx, run, updatedJobs...)
	EmitJobsIfReadyByJobs(updatedJobs)
	NotifyWorkflowJobsStatusUpdate(ctx, updatedJobs...)

	reloaded, err := actions_model.GetRunByRepoAndID(ctx, run.RepoID, run.ID)
	if err != nil {
		return nil, fmt.Errorf("GetRunByRepoAndID: %w", err)
	}
	statusAfter = reloaded.Status.String()
	jobsActiveAfter = countActiveJobs(ctx, run, jobs)
	if len(updatedJobs) > 0 || reloaded.Status != run.Status {
		NotifyWorkflowRunStatusUpdate(ctx, reloaded)
	}
	if len(updatedJobs) == 0 && reloaded.Status != run.Status {
		// the run's status was updated, so emit it for the emitter to check
		if err := EmitJobsIfReadyByRun(run.ID); err != nil {
			log.Error("Check jobs of run %d: %v", run.ID, err)
		}
	}
	return reloaded, nil
}

// countActiveJobs counts the given jobs the database still holds as not done, -1 when they cannot be read.
func countActiveJobs(ctx context.Context, run *actions_model.ActionRun, given []*actions_model.ActionRunJob) int {
	current, err := actions_model.GetRunJobsByRunAndAttemptID(ctx, run.ID, run.LatestAttemptID)
	if err != nil {
		return -1
	}
	ids := make(map[int64]bool, len(given))
	for _, job := range given {
		ids[job.ID] = true
	}
	active := 0
	for _, job := range current {
		if ids[job.ID] && !job.Status.IsDone() {
			active++
		}
	}
	return active
}

func cancellableJobs(run *actions_model.ActionRun, jobs []*actions_model.ActionRunJob, force bool) []*actions_model.ActionRunJob {
	if force || (run.Started.IsZero() && !run.Status.In(actions_model.StatusRunning, actions_model.StatusCancelling)) {
		return jobs
	}
	toCancel := make([]*actions_model.ActionRunJob, 0, len(jobs))
	for _, job := range jobs {
		if !runsAfterCancellation(job) {
			toCancel = append(toCancel, job)
		}
	}
	return toCancel
}

func runsAfterCancellation(job *actions_model.ActionRunJob) bool {
	if job.Status.IsDone() {
		return false
	}
	parsed, err := job.ParseJob()
	if err != nil || parsed.If.Value == "" {
		return false
	}
	condition := jobparser.IfExpression(parsed.If.Value)
	return expreval.CallsFunction(condition, "always") && !expreval.CallsFunction(condition, "cancelled")
}
