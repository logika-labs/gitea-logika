// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package actions

import (
	"context"

	"gitea.dev/models/db"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/services/actions")

// finishSpan closes a unit of work with its outcome, failing it when err is set
func finishSpan(span trace.Span, err error, outcome string) {
	span.SetAttributes(attribute.String("outcome", outcome))
	if outcome == "partial" && err == nil {
		span.SetStatus(codes.Error, "partial")
	}
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.End()
}

// logWorkflowSkip logs a detected workflow that gets no run, as a child of actions_notify
func logWorkflowSkip(ctx context.Context, workflowID, triggerEvent string, workflowRepoID int64, isScoped bool, decision string) {
	_, span := tracer.Start(ctx, "actions_notify.workflow", trace.WithAttributes(
		attribute.String("workflow_id", workflowID),
		attribute.String("workflow_trigger_event", triggerEvent),
		attribute.Int64("workflow_repo_id", workflowRepoID),
		attribute.Bool("is_scoped_run", isScoped),
		attribute.String("workflow_decision", decision),
	))
	span.End()
}

// readRunWorkflowRepoID reads back the repository a stored run takes its workflow from
func readRunWorkflowRepoID(ctx context.Context, span trace.Span, runID int64) int64 {
	var id int64
	if _, err := db.GetEngine(ctx).Table("action_run").Where("id = ?", runID).Cols("workflow_repo_id").Get(&id); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return -1
	}
	return id
}
