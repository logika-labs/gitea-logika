// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package issue

import (
	"context"
	"errors"

	"gitea.dev/models/db"
	issues_model "gitea.dev/models/issues"
	access_model "gitea.dev/models/perm/access"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/services/issue")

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

func readBool(ctx context.Context, table, col string, id int64) bool {
	var v bool
	if _, err := db.GetEngine(ctx).Table(table).Where("id = ?", id).Cols(col).Get(&v); err != nil {
		failSpan(trace.SpanFromContext(ctx), err)
	}
	return v
}

func readInt(ctx context.Context, table, col string, id int64) int64 {
	var v int64
	if _, err := db.GetEngine(ctx).Table(table).Where("id = ?", id).Cols(col).Get(&v); err != nil {
		failSpan(trace.SpanFromContext(ctx), err)
		return -1
	}
	return v
}

func openBlockers(ctx context.Context, issueID int64) int64 {
	return countRows(ctx, "issue_dependency", "issue_id = ? AND dependency_id IN (SELECT id FROM issue WHERE is_closed = ?)", issueID, false)
}

func countBlocks(ctx context.Context, blockerID, blockeeID int64) int64 {
	if blockerID == 0 {
		return 0
	}
	return countRows(ctx, "user_blocking", "blocker_id = ? AND blockee_id = ?", blockerID, blockeeID)
}

// blockAttrs are the inputs of the blocked-user refusal: whether the poster or the owner blocked the actor, counted apart
func blockAttrs(ctx context.Context, doer *user_model.User, posterID, ownerID int64) []attribute.KeyValue {
	return []attribute.KeyValue{
		attribute.Int64("actor_id", doer.ID),
		attribute.Bool("actor_is_admin", doer.IsAdmin),
		attribute.Int64("issue_poster_id", posterID),
		attribute.Int64("owner_id", ownerID),
		attribute.Bool("actor_blocked_by_poster", countBlocks(ctx, posterID, doer.ID) > 0),
		attribute.Bool("actor_blocked_by_owner", countBlocks(ctx, ownerID, doer.ID) > 0),
	}
}

// refusedIfBlocked is the blocked-user check of the comment and content writes, logging the repository admin
// exemption it read; it returns ErrBlockedUser when the actor is refused
func refusedIfBlocked(ctx context.Context, span trace.Span, doer *user_model.User, posterID int64, repo *repo_model.Repository) error {
	if !user_model.IsUserBlockedBy(ctx, doer, posterID, repo.OwnerID) {
		return nil
	}
	isRepoAdmin := access_model.IsUserRepoAdmin(ctx, repo, doer)
	span.SetAttributes(attribute.Bool("actor_is_repo_admin", isRepoAdmin))
	if !isRepoAdmin {
		return user_model.ErrBlockedUser
	}
	return nil
}

// writeOutcome names the outcome of a comment or content write from its error, failing the span on our own errors
func writeOutcome(span trace.Span, err error) string {
	switch {
	case err == nil:
		return "done"
	case errors.Is(err, user_model.ErrBlockedUser):
		return "refused_blocked"
	case errors.Is(err, issues_model.ErrCommentAlreadyChanged), errors.Is(err, issues_model.ErrIssueAlreadyChanged):
		return "refused_changed_concurrently"
	}
	failSpan(span, err)
	return "failed"
}

func countOrphanIssues(ctx context.Context) int64 {
	return countRows(ctx, "issue", "repo_id NOT IN (SELECT id FROM repository)")
}

func doerID(doer *user_model.User) int64 {
	if doer == nil {
		return 0
	}
	return doer.ID
}
