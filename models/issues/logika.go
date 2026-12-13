// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package issues

import (
	"context"

	"gitea.dev/models/db"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/logika"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

func doerIDOf(doer *user_model.User) int64 {
	if doer == nil {
		return 0
	}
	return doer.ID
}

// endSpan closes a span of a unit of work: outcome "error" marks the span failed with err, any other outcome is an
// answer the code gave on purpose, so err (a refusal such as an already closed issue) is not recorded as a failure.
func endSpan(span trace.Span, outcome string, err error) {
	span.SetAttributes(attribute.String("outcome", outcome))
	if outcome == "error" {
		logika.Fail(span, err)
	}
	span.End()
}

// RecordRepoIssueCounters sets the repository's stored issue (or pull) counters and the number of rows they stand for,
// read apart from the code that maintains them. A failed read leaves the attributes unset.
func RecordRepoIssueCounters(ctx context.Context, span trace.Span, repoID int64, isPull bool) {
	repo := &repo_model.Repository{}
	has, err := db.GetEngine(ctx).ID(repoID).Cols("num_issues", "num_closed_issues", "num_pulls", "num_closed_pulls").Get(repo)
	if err != nil || !has {
		return
	}
	counted, err := db.GetEngine(ctx).Where("repo_id = ? AND is_pull = ?", repoID, isPull).Count(new(Issue))
	if err != nil {
		return
	}
	countedClosed, err := db.GetEngine(ctx).Where("repo_id = ? AND is_pull = ? AND is_closed = ?", repoID, isPull, true).Count(new(Issue))
	if err != nil {
		return
	}
	span.SetAttributes(
		attribute.Int64("repo_issue_counter_total", int64(util.Iif(isPull, repo.NumPulls, repo.NumIssues))),
		attribute.Int64("repo_issue_counter_closed", int64(util.Iif(isPull, repo.NumClosedPulls, repo.NumClosedIssues))),
		attribute.Int64("repo_issue_rows_total", counted),
		attribute.Int64("repo_issue_rows_closed", countedClosed),
	)
}

// IssueChildRows counts the rows of other tables that still point at the issue (its comments, labels, assignees,
// reactions, pins, notifications and so on), which a deleted issue should leave none of.
func IssueChildRows(ctx context.Context, issueID int64) int64 {
	var total int64
	e := db.GetEngine(ctx)
	for _, bean := range []any{
		&ContentHistory{IssueID: issueID}, &Comment{IssueID: issueID}, &IssueLabel{IssueID: issueID}, &IssueDependency{IssueID: issueID},
		&IssueAssignees{IssueID: issueID}, &IssueUser{IssueID: issueID}, &Reaction{IssueID: issueID}, &IssueWatch{IssueID: issueID},
		&Stopwatch{IssueID: issueID}, &TrackedTime{IssueID: issueID}, &IssuePin{IssueID: issueID}, &PullRequest{IssueID: issueID},
		&Comment{RefIssueID: issueID}, &Comment{DependentIssueID: issueID}, &IssueDependency{DependencyID: issueID},
	} {
		if n, err := e.Count(bean); err == nil {
			total += n
		}
	}
	return total
}

// LabelsWithStaleCounters counts, among the labels, those whose stored issue counter differs from the issue_label rows.
func LabelsWithStaleCounters(ctx context.Context, labelIDs []int64) int64 {
	var stale int64
	for _, id := range labelIDs {
		label := &Label{}
		has, err := db.GetEngine(ctx).ID(id).Cols("num_issues").Get(label)
		if err != nil || !has {
			continue
		}
		if n, err := db.GetEngine(ctx).Where("label_id = ?", id).Count(new(IssueLabel)); err == nil && n != int64(label.NumIssues) {
			stale++
		}
	}
	return stale
}
