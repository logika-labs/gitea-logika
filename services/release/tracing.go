// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package release

import (
	"context"
	"errors"
	"strings"

	"gitea.dev/models/db"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/modules/git"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/services/release")

func failSpan(span trace.Span, err error) {
	span.RecordError(err)
	span.SetStatus(codes.Error, err.Error())
}

func countRows(ctx context.Context, table, cond string, args ...any) int64 {
	n, err := db.GetEngine(ctx).Table(table).Where(cond, args...).Count()
	if err != nil {
		failSpan(trace.SpanFromContext(ctx), err)
		return -1
	}
	return n
}

// releaseRefusal names the refusals createTag and the release functions return for the request
func releaseRefusal(err error) string {
	switch {
	case errors.As(err, new(repo_model.ErrReleaseAlreadyExist)), errors.As(err, new(ErrTagAlreadyExists)):
		return "refused_exists"
	case errors.As(err, new(ErrProtectedTagName)):
		return "refused_protected"
	case errors.As(err, new(ErrInvalidTagName)):
		return "refused_invalid_tag"
	case errors.As(err, new(repo_model.ErrRepoIsArchived)):
		return "refused_archived"
	}
	return ""
}

// endReleaseSpan sets the outcome and the state of the tag and its release rows after the work
func endReleaseSpan(ctx context.Context, span trace.Span, repo *repo_model.Repository, repoID int64, tagName string, err error) {
	outcome := "done"
	if err != nil {
		if outcome = releaseRefusal(err); outcome == "" {
			outcome = "failed"
			failSpan(span, err)
		}
	}
	span.SetAttributes(
		attribute.String("outcome", outcome),
		attribute.Int64("release_rows_for_tag_after", countRows(ctx, "`release`", "repo_id = ? AND lower_tag_name = ?", repoID, strings.ToLower(tagName))),
	)
	if repo != nil {
		span.SetAttributes(attribute.Bool("git_tag_exists_after", git.IsTagExist(ctx, repo, tagName)))
	}
	span.End()
}

func readBool(ctx context.Context, releaseID int64, col string) bool {
	var v bool
	if _, err := db.GetEngine(ctx).Table("`release`").Where("id = ?", releaseID).Cols(col).Get(&v); err != nil {
		failSpan(trace.SpanFromContext(ctx), err)
	}
	return v
}

func readInt(ctx context.Context, releaseID int64, col string) int64 {
	var v int64
	if _, err := db.GetEngine(ctx).Table("`release`").Where("id = ?", releaseID).Cols(col).Get(&v); err != nil {
		failSpan(trace.SpanFromContext(ctx), err)
	}
	return v
}

func countAttachmentsLeft(ctx context.Context, releaseID int64, uuids []string) int64 {
	if len(uuids) == 0 {
		return 0
	}
	n, err := db.GetEngine(ctx).Table("attachment").Where("release_id = ?", releaseID).In("uuid", uuids).Count()
	if err != nil {
		failSpan(trace.SpanFromContext(ctx), err)
		return -1
	}
	return n
}
