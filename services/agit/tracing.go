// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package agit

import (
	"context"

	"gitea.dev/models/db"
	issues_model "gitea.dev/models/issues"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/services/agit")

func failSpan(span trace.Span, err error) {
	span.RecordError(err)
	span.SetStatus(codes.Error, err.Error())
}

// countBaseBranchCandidates counts, apart from the resolver's loop, the active branches named as the
// pushed refs/for/<name> or as one of its prefixes before a slash
func countBaseBranchCandidates(ctx context.Context, repoID int64, forBranch string) int64 {
	names := []string{forBranch}
	for i, c := range forBranch {
		if c == '/' {
			names = append(names, forBranch[:i])
		}
	}
	n, err := db.GetEngine(ctx).Table("branch").Where("repo_id = ? AND is_deleted = ?", repoID, false).In("name", names).Count()
	if err != nil {
		failSpan(trace.SpanFromContext(ctx), err)
		return -1
	}
	return n
}

func countAgitPullsWithPrefix(ctx context.Context, posterID int64, prefix string) int64 {
	n, err := db.GetEngine(ctx).Table("pull_request").
		Join("INNER", "issue", "issue.id = pull_request.issue_id").
		Where("pull_request.has_merged = ? AND pull_request.flow = ? AND issue.is_closed = ? AND issue.poster_id = ?", false, issues_model.PullRequestFlowAGit, false, posterID).
		And("pull_request.head_branch LIKE ?", prefix+"%").
		Count()
	if err != nil {
		failSpan(trace.SpanFromContext(ctx), err)
		return -1
	}
	return n
}
