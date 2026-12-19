// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package pull

import (
	"context"

	"gitea.dev/models/db"
	git_model "gitea.dev/models/git"
	issues_model "gitea.dev/models/issues"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/services/pull")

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

var allMergeStyles = []repo_model.MergeStyle{
	repo_model.MergeStyleMerge, repo_model.MergeStyleRebase, repo_model.MergeStyleRebaseMerge,
	repo_model.MergeStyleSquash, repo_model.MergeStyleFastForwardOnly, repo_model.MergeStyleManuallyMerged,
}

func allowedMergeStyles(cfg *repo_model.PullRequestsConfig) []string {
	allowed := make([]string, 0, len(allMergeStyles))
	for _, s := range allMergeStyles {
		if cfg.IsMergeStyleAllowed(s) {
			allowed = append(allowed, string(s))
		}
	}
	return allowed
}

// PullRequestStatusName names a pull request status for logs
func PullRequestStatusName(st issues_model.PullRequestStatus) string {
	switch st {
	case issues_model.PullRequestStatusConflict:
		return "conflict"
	case issues_model.PullRequestStatusChecking:
		return "checking"
	case issues_model.PullRequestStatusMergeable:
		return "mergeable"
	case issues_model.PullRequestStatusManuallyMerged:
		return "manually_merged"
	case issues_model.PullRequestStatusError:
		return "error"
	case issues_model.PullRequestStatusEmpty:
		return "empty"
	case issues_model.PullRequestStatusAncestor:
		return "ancestor"
	}
	return "unknown"
}

func readBool(ctx context.Context, table, col string, id int64) bool {
	var v bool
	if _, err := db.GetEngine(ctx).Table(table).Where("id=?", id).Cols(col).Get(&v); err != nil {
		failSpan(trace.SpanFromContext(ctx), err)
	}
	return v
}

func readStr(ctx context.Context, table, col string, id int64) (string, bool) {
	var v string
	has, err := db.GetEngine(ctx).Table(table).Where("id=?", id).Cols(col).Get(&v)
	if err != nil {
		failSpan(trace.SpanFromContext(ctx), err)
	}
	return v, has && err == nil
}

func idOf(u *user_model.User) int64 {
	if u == nil {
		return 0
	}
	return u.ID
}

func ruleIDOf(pb *git_model.ProtectedBranch) int64 {
	if pb == nil {
		return 0
	}
	return pb.ID
}
