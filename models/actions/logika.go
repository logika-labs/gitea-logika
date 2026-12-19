// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package actions

import (
	"context"
	"strings"

	"gitea.dev/models/db"
	"gitea.dev/models/perm"
	repo_model "gitea.dev/models/repo"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/models/actions")

// endSpan closes a unit of work: a refusal of the caller's request (outcome refused_*) ends clean, any other error fails it.
func endSpan(span trace.Span, err error, outcome string) {
	if err != nil && !strings.HasPrefix(outcome, "refused_") {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		if outcome == "done" {
			outcome = "failed"
		}
	}
	span.SetAttributes(attribute.String("outcome", outcome))
	span.End()
}

// readJobState reads a job's status and task as stored, to log a write's state before and after it.
func readJobState(ctx context.Context, jobID int64) (status Status, taskID int64, has bool, err error) {
	var row struct {
		Status Status
		TaskID int64
	}
	has, err = db.GetEngine(ctx).Table("action_run_job").Where("id = ?", jobID).Cols("status", "task_id").Get(&row)
	return row.Status, row.TaskID, has, err
}

func maxAccessMode(p repo_model.ActionsTokenPermissions) perm.AccessMode {
	ret := perm.AccessModeNone
	for _, u := range repo_model.ActionsTokenUnitTypes {
		ret = max(ret, p.UnitAccessModes[u])
	}
	return ret
}

var artifactStatusNames = map[ArtifactStatus]string{
	ArtifactStatusUploadPending:   "upload_pending",
	ArtifactStatusUploadConfirmed: "upload_confirmed",
	ArtifactStatusUploadError:     "upload_error",
	ArtifactStatusExpired:         "expired",
	ArtifactStatusPendingDeletion: "pending_deletion",
	ArtifactStatusDeleted:         "deleted",
}

func artifactStatusName(s ArtifactStatus) string {
	if n, ok := artifactStatusNames[s]; ok {
		return n
	}
	return "unknown"
}

// logRunJobsStatus logs a run's status beside a count of its jobs by state, taken apart from AggregateJobStatus.
func logRunJobsStatus(span trace.Span, jobs []*ActionRunJob, after Status) {
	var done, failed, active int64
	for _, j := range jobs {
		switch {
		case j.Status.IsDone():
			done++
			if j.Status == StatusFailure && !j.ContinueOnError {
				failed++
			}
		case j.Status.In(StatusWaiting, StatusRunning, StatusBlocked, StatusCancelling, StatusPending):
			active++
		}
	}
	span.SetAttributes(
		attribute.String("run_status_after", after.String()),
		attribute.Int64("run_jobs_total", int64(len(jobs))),
		attribute.Int64("run_jobs_done", done),
		attribute.Int64("run_jobs_failed", failed),
		attribute.Int64("run_jobs_active", active),
	)
}
