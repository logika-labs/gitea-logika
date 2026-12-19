// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"context"
	"strings"

	"gitea.dev/models/db"
	"gitea.dev/modules/log"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/models/repo")

// endSpan fails the span on an error unless the outcome is a refusal of the caller's request.
func endSpan(span trace.Span, outcome string, err error) {
	if err != nil && !strings.HasPrefix(outcome, "refused_") {
		outcome = "failed"
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.SetAttributes(attribute.String("outcome", outcome))
	span.End()
}

// countSQL reads a figure for the span from the database, -1 when the query fails.
func countSQL(ctx context.Context, sql string, args ...any) int64 {
	var n int64
	if _, err := db.GetEngine(ctx).SQL(sql, args...).Get(&n); err != nil {
		log.Error("countSQL %q: %v", sql, err)
		return -1
	}
	return n
}

// readSQLString reads a text value for the span from the database, empty when no row matches.
func readSQLString(ctx context.Context, sql string, args ...any) string {
	var s string
	if _, err := db.GetEngine(ctx).SQL(sql, args...).Get(&s); err != nil {
		log.Error("readSQLString %q: %v", sql, err)
		return "<error>"
	}
	return s
}
