// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repository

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

var tracer = otel.Tracer("gitea.dev/modules/repository")

// endSpan fails the span on an error unless the outcome is a refusal of the caller's request
func endSpan(span trace.Span, outcome string, err error) {
	if err != nil && !strings.HasPrefix(outcome, "refused_") {
		outcome = "failed"
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.SetAttributes(attribute.String("outcome", outcome))
	span.End()
}

// countSQL reads a figure apart from the code under judgement, -1 when the query fails
func countSQL(ctx context.Context, sql string, args ...any) int64 {
	var n int64
	if _, err := db.GetEngine(ctx).SQL(sql, args...).Get(&n); err != nil {
		log.Error("countSQL %q: %v", sql, err)
		return -1
	}
	return n
}

// tagsMissingRelease counts the git tags no release row names, read apart from the sync's own diff, -1 when the query fails
func tagsMissingRelease(ctx context.Context, repoID int64, tagNames []string) int64 {
	var stored []string
	if err := db.GetEngine(ctx).Table("release").Where("repo_id = ?", repoID).Cols("lower_tag_name").Find(&stored); err != nil {
		log.Error("tagsMissingRelease: %v", err)
		return -1
	}
	have := make(map[string]bool, len(stored))
	for _, name := range stored {
		have[name] = true
	}
	var missing int64
	for _, name := range tagNames {
		if !have[strings.ToLower(name)] {
			missing++
		}
	}
	return missing
}
