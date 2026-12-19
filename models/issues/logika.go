// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package issues

import (
	"context"
	"slices"
	"strings"
	"unicode/utf8"

	"gitea.dev/models/db"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/models/issues")

// endSpan closes a unit of work: a refusal of the caller's request (outcome refused_*) ends clean, any other error fails it.
func endSpan(span trace.Span, err error, outcome string) {
	if err != nil && !strings.HasPrefix(outcome, "refused_") {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		outcome = "failed"
	}
	span.SetAttributes(attribute.String("outcome", outcome))
	span.End()
}

// readInt64Cols reads integer columns of one row as stored, for logging a write's state before and after it.
func readInt64Cols(ctx context.Context, table string, id int64, cols ...string) ([]int64, error) {
	vals := make([]int64, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	_, err := db.GetEngine(ctx).Table(table).Where("id = ?", id).Cols(cols...).Get(ptrs...)
	return vals, err
}

func countRows(ctx context.Context, table, cond string, args ...any) (int64, error) {
	return db.GetEngine(ctx).Table(table).Where(cond, args...).Count()
}

// issueCounters is what a change of an issue's state moves: the issue's own state and the counters denormalized from it.
type issueCounters struct {
	closed         bool
	repoTotal      int64
	repoClosed     int64
	msIssues       int64
	msClosed       int64
	labelCount     int64
	labelsIssues   int64
	labelsClosed   int64
	blockersOpen   int64
	hasStoredState bool
}

func readIssueCounters(ctx context.Context, issueID, repoID, milestoneID int64, isPull bool) (c issueCounters, err error) {
	e := db.GetEngine(ctx)
	if c.hasStoredState, err = e.Table("issue").Where("id = ?", issueID).Cols("is_closed").Get(&c.closed); err != nil {
		return c, err
	}
	totalCol, closedCol := "num_issues", "num_closed_issues"
	if isPull {
		totalCol, closedCol = "num_pulls", "num_closed_pulls"
	}
	repo, err := readInt64Cols(ctx, "repository", repoID, totalCol, closedCol)
	if err != nil {
		return c, err
	}
	c.repoTotal, c.repoClosed = repo[0], repo[1]
	if milestoneID > 0 {
		ms, err := readInt64Cols(ctx, "milestone", milestoneID, "num_issues", "num_closed_issues")
		if err != nil {
			return c, err
		}
		c.msIssues, c.msClosed = ms[0], ms[1]
	}
	var labels struct {
		LabelCount int64
		SumIssues  int64
		SumClosed  int64
	}
	if _, err = e.SQL("SELECT count(*) AS label_count, coalesce(sum(label.num_issues), 0) AS sum_issues, coalesce(sum(label.num_closed_issues), 0) AS sum_closed FROM issue_label INNER JOIN label ON label.id = issue_label.label_id WHERE issue_label.issue_id = ?", issueID).Get(&labels); err != nil {
		return c, err
	}
	c.labelCount, c.labelsIssues, c.labelsClosed = labels.LabelCount, labels.SumIssues, labels.SumClosed
	c.blockersOpen, err = e.Table("issue_dependency").
		Join("INNER", "issue", "issue.id = issue_dependency.dependency_id").
		Where("issue_dependency.issue_id = ? AND issue.is_closed = ?", issueID, false).
		Count()
	return c, err
}

func (c issueCounters) beforeAttrs() []attribute.KeyValue {
	return []attribute.KeyValue{
		attribute.Bool("issue_closed_before", c.closed),
		attribute.Int64("repo_issue_total_before", c.repoTotal),
		attribute.Int64("repo_issue_closed_before", c.repoClosed),
		attribute.Int64("milestone_num_issues_before", c.msIssues),
		attribute.Int64("milestone_num_closed_issues_before", c.msClosed),
		attribute.Int64("issue_label_count", c.labelCount),
		attribute.Int64("labels_num_issues_before", c.labelsIssues),
		attribute.Int64("labels_num_closed_issues_before", c.labelsClosed),
		attribute.Int64("issue_blockers_open", c.blockersOpen),
	}
}

func (c issueCounters) afterAttrs() []attribute.KeyValue {
	return []attribute.KeyValue{
		attribute.Bool("issue_closed_after", c.closed),
		attribute.Int64("repo_issue_total_after", c.repoTotal),
		attribute.Int64("repo_issue_closed_after", c.repoClosed),
		attribute.Int64("milestone_num_issues_after", c.msIssues),
		attribute.Int64("milestone_num_closed_issues_after", c.msClosed),
		attribute.Int64("labels_num_issues_after", c.labelsIssues),
		attribute.Int64("labels_num_closed_issues_after", c.labelsClosed),
	}
}

func actorID(u *user_model.User) int64 {
	if u == nil {
		return 0
	}
	return u.ID
}

func reviewTypeName(t ReviewType) string {
	switch t {
	case ReviewTypePending:
		return "pending"
	case ReviewTypeApprove:
		return "approve"
	case ReviewTypeComment:
		return "comment"
	case ReviewTypeReject:
		return "reject"
	case ReviewTypeRequest:
		return "request"
	}
	return "unknown"
}

// setReviewerState logs, by queries of its own, the reviewer's stored review requests and undismissed verdicts on the issue other than review excludeID.
func setReviewerState(ctx context.Context, span trace.Span, issueID, reviewerID, excludeID int64, after bool) error {
	requests, err := countRows(ctx, "review", "issue_id = ? AND reviewer_id = ? AND type = ?", issueID, reviewerID, ReviewTypeRequest)
	if err != nil {
		return err
	}
	verdicts, err := countRows(ctx, "review", "issue_id = ? AND reviewer_id = ? AND id <> ? AND type IN (?, ?) AND dismissed = ?", issueID, reviewerID, excludeID, ReviewTypeApprove, ReviewTypeReject, false)
	if err != nil {
		return err
	}
	if after {
		span.SetAttributes(attribute.Int64("reviewer_requests_after", requests), attribute.Int64("reviewer_other_verdicts_after", verdicts))
	} else {
		span.SetAttributes(attribute.Int64("reviewer_requests_before", requests), attribute.Int64("reviewer_other_verdicts_before", verdicts))
	}
	return nil
}

// setTrackedState logs, by queries of its own, a user's running stopwatches and the time they tracked on the issue, before or after a change.
func setTrackedState(ctx context.Context, span trace.Span, userID, issueID int64, after bool) error {
	running, err := countRows(ctx, "stopwatch", "user_id = ?", userID)
	if err != nil {
		return err
	}
	onIssue, err := countRows(ctx, "stopwatch", "user_id = ? AND issue_id = ?", userID, issueID)
	if err != nil {
		return err
	}
	var tracked int64
	if _, err = db.GetEngine(ctx).SQL("SELECT coalesce(sum(time), 0) FROM tracked_time WHERE user_id = ? AND issue_id = ? AND deleted = ?", userID, issueID, false).Get(&tracked); err != nil {
		return err
	}
	if after {
		span.SetAttributes(attribute.Int64("user_stopwatches_after", running), attribute.Int64("issue_stopwatches_after", onIssue), attribute.Int64("tracked_seconds_after", tracked))
	} else {
		span.SetAttributes(attribute.Int64("user_stopwatches_before", running), attribute.Int64("issue_stopwatches_before", onIssue), attribute.Int64("tracked_seconds_before", tracked))
	}
	return nil
}

// countMissing counts the values of want absent from have.
func countMissing(want, have []int64) int64 {
	n := int64(0)
	for _, v := range want {
		if !slices.Contains(have, v) {
			n++
		}
	}
	return n
}

// issueFieldState is an issue's editable fields as stored, read before and after an edit.
type issueFieldState struct {
	Name           string
	Ref            string
	ContentVersion int64
	DeadlineUnix   int64
	TimeEstimate   int64
}

func readIssueFields(ctx context.Context, issueID int64) (s issueFieldState, err error) {
	_, err = db.GetEngine(ctx).Table("issue").Where("id = ?", issueID).Cols("name", "ref", "content_version", "deadline_unix", "time_estimate").Get(&s)
	return s, err
}

func setIssueFields(ctx context.Context, span trace.Span, issueID int64, after bool) error {
	s, err := readIssueFields(ctx, issueID)
	if err != nil {
		return err
	}
	if after {
		span.SetAttributes(
			attribute.Int64("issue_title_length_after", int64(utf8.RuneCountInString(s.Name))),
			attribute.String("issue_ref_after", s.Ref),
			attribute.Int64("content_version_after", s.ContentVersion),
			attribute.Int64("issue_deadline_after", s.DeadlineUnix),
			attribute.Int64("issue_time_estimate_after", s.TimeEstimate),
		)
	} else {
		span.SetAttributes(
			attribute.String("issue_ref_before", s.Ref),
			attribute.Int64("content_version_before", s.ContentVersion),
			attribute.Int64("issue_deadline_before", s.DeadlineUnix),
			attribute.Int64("issue_time_estimate_before", s.TimeEstimate),
		)
	}
	return nil
}

// setAttachmentsBefore classifies, by a query of its own, the stored attachments a caller asks to link to an issue.
func setAttachmentsBefore(ctx context.Context, span trace.Span, issue *Issue, uuids []string) error {
	var rows []struct {
		RepoID      int64
		IssueID     int64
		ReleaseID   int64
		CreatedUnix int64
	}
	if err := db.GetEngine(ctx).Table("attachment").In("uuid", uuids).Cols("repo_id", "issue_id", "release_id", "created_unix").Find(&rows); err != nil {
		return err
	}
	var foreign, elsewhere, inRelease int64
	for _, r := range rows {
		legacy := r.RepoID == 0 && r.CreatedUnix < int64(repo_model.LegacyAttachmentMissingRepoIDCutoff)
		if r.RepoID != issue.RepoID && !legacy {
			foreign++
		}
		if r.IssueID != 0 && r.IssueID != issue.ID {
			elsewhere++
		}
		if r.ReleaseID != 0 {
			inRelease++
		}
	}
	span.SetAttributes(
		attribute.Int64("repo_id", issue.RepoID),
		attribute.Int64("attachments_found", int64(len(rows))),
		attribute.Int64("attachments_foreign_repo", foreign),
		attribute.Int64("attachments_linked_elsewhere", elsewhere),
		attribute.Int64("attachments_in_release", inRelease),
	)
	return nil
}

func setAttachmentsAfter(ctx context.Context, span trace.Span, issueID, commentID int64, uuids []string) error {
	linked, err := db.GetEngine(ctx).Table("attachment").In("uuid", uuids).And("issue_id = ? AND comment_id = ?", issueID, commentID).Count()
	if err != nil {
		return err
	}
	span.SetAttributes(attribute.Int64("attachments_linked_after", linked))
	return nil
}

// pullStoredState is a pull request's merge-relevant columns as stored.
type pullStoredState struct {
	HasMerged           bool
	Status              int64
	CommitsAhead        int64
	CommitsBehind       int64
	AllowMaintainerEdit bool
}

func setPullState(ctx context.Context, span trace.Span, pullID int64, after bool) error {
	var s pullStoredState
	if _, err := db.GetEngine(ctx).Table("pull_request").Where("id = ?", pullID).Cols("has_merged", "status", "commits_ahead", "commits_behind", "allow_maintainer_edit").Get(&s); err != nil {
		return err
	}
	if after {
		span.SetAttributes(
			attribute.Bool("pull_merged_after", s.HasMerged),
			attribute.Int64("pull_status_after", s.Status),
			attribute.Int64("pull_commits_ahead_after", s.CommitsAhead),
			attribute.Int64("pull_commits_behind_after", s.CommitsBehind),
			attribute.Bool("pull_allow_maintainer_edit_after", s.AllowMaintainerEdit),
		)
	} else {
		span.SetAttributes(
			attribute.Bool("pull_merged_before", s.HasMerged),
			attribute.Int64("pull_status_before", s.Status),
		)
	}
	return nil
}

// setBulkResult logs the rows a bulk change affected and, by a query of its own (leftSQL counts), the rows it should have left none of.
func setBulkResult(ctx context.Context, span trace.Span, affected int64, leftSQL string, args ...any) error {
	var left int64
	if _, err := db.GetEngine(ctx).SQL(leftSQL, args...).Get(&left); err != nil {
		return err
	}
	span.SetAttributes(attribute.Int64("bulk_rows_affected", affected), attribute.Int64("bulk_rows_left", left))
	return nil
}
