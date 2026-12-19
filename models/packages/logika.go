// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package packages

import (
	"context"
	"strings"

	"gitea.dev/models/db"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/models/packages")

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

func countRows(ctx context.Context, table, cond string, args ...any) (int64, error) {
	return db.GetEngine(ctx).Table(table).Where(cond, args...).Count()
}

// setCount logs a count taken by a query of its own, or fails the span with the query's error.
func setCount(ctx context.Context, span trace.Span, key, table, cond string, args ...any) error {
	n, err := countRows(ctx, table, cond, args...)
	if err != nil {
		return err
	}
	span.SetAttributes(attribute.Int64(key, n))
	return nil
}
