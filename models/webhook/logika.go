// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package webhook

import (
	"context"
	"strings"

	"gitea.dev/models/db"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/models/webhook")

// endSpan closes a unit of work: a refusal or skip (outcome refused_*, skipped_*) ends clean, any other error fails it.
func endSpan(span trace.Span, err error, outcome string) {
	if err != nil && !strings.HasPrefix(outcome, "refused_") && !strings.HasPrefix(outcome, "skipped_") {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		if outcome == "done" {
			outcome = "failed"
		}
	}
	span.SetAttributes(attribute.String("outcome", outcome))
	span.End()
}

// logHookTasksOverRetention counts, apart from the cleanup's own queries, the delivered tasks its retention setting says should be gone.
func logHookTasksOverRetention(ctx context.Context, span trace.Span, cleanupType HookTaskCleanupType, threshold int64, keep int) error {
	var over int64
	var err error
	if cleanupType == OlderThan {
		over, err = db.GetEngine(ctx).Table("hook_task").Where("is_delivered = ? AND delivered < ?", true, threshold).Count()
	} else {
		_, err = db.GetEngine(ctx).SQL("SELECT count(*) FROM (SELECT hook_task.hook_id FROM hook_task INNER JOIN webhook ON webhook.id = hook_task.hook_id WHERE hook_task.is_delivered = ? GROUP BY hook_task.hook_id HAVING count(*) > ?) over_kept", true, keep).Get(&over)
	}
	span.SetAttributes(attribute.Int64("hook_tasks_over_retention", over))
	return err
}

func logHookTasksRemaining(ctx context.Context, span trace.Span, hookID int64) error {
	n, err := db.GetEngine(ctx).Table("hook_task").Where("hook_id = ?", hookID).Count()
	span.SetAttributes(attribute.Int64("hook_tasks_remaining", n))
	return err
}
