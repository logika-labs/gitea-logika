// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package issue

import (
	"context"

	"gitea.dev/models/db"
	issues_model "gitea.dev/models/issues"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/log"
	notify_service "gitea.dev/services/notify"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

func statusAttrs(ctx context.Context, issue *issues_model.Issue, doer *user_model.User, commitID string) trace.SpanStartOption {
	return trace.WithAttributes(
		attribute.Int64("issue_id", issue.ID),
		attribute.Int64("repo_id", issue.RepoID),
		attribute.Int64("actor_id", doer.ID),
		attribute.Bool("is_pull", issue.IsPull),
		attribute.Bool("by_commit", commitID != ""),
		attribute.Bool("issue_is_closed_before", issue.IsClosed),
		attribute.Int64("open_blockers_before", openBlockers(ctx, issue.ID)),
	)
}

func endStatusSpan(ctx context.Context, span trace.Span, issueID int64, err error) {
	outcome := "done"
	switch {
	case issues_model.IsErrDependenciesLeft(err):
		outcome = "refused_dependencies"
	case issues_model.IsErrIssueIsClosed(err):
		outcome = "refused_already_closed"
	case err != nil:
		outcome = "failed"
		failSpan(span, err)
	}
	span.SetAttributes(attribute.String("outcome", outcome), attribute.Bool("issue_is_closed_after", readBool(ctx, "issue", "is_closed", issueID)))
	span.End()
}

// CloseIssue close an issue.
func CloseIssue(ctx context.Context, issue *issues_model.Issue, doer *user_model.User, commitID string) (err error) {
	ctx, span := tracer.Start(ctx, "issue_close", statusAttrs(ctx, issue, doer, commitID))
	defer func() { endStatusSpan(ctx, span, issue.ID, err) }()
	var comment *issues_model.Comment
	var stopwatchFinished bool
	if err := db.WithTx(ctx, func(ctx context.Context) error {
		var err error
		comment, err = issues_model.CloseIssue(ctx, issue, doer)
		if err != nil {
			if issues_model.IsErrDependenciesLeft(err) {
				if _, err := issues_model.FinishIssueStopwatch(ctx, doer, issue); err != nil {
					log.Error("Unable to stop stopwatch for issue[%d]#%d: %v", issue.ID, issue.Index, err)
					failSpan(span, err)
				}
			}
			return err
		}

		stopwatchFinished, err = issues_model.FinishIssueStopwatch(ctx, doer, issue)
		return err
	}); err != nil {
		return err
	}

	// after the tx: publishing inside it would announce a change a rollback undoes
	if stopwatchFinished {
		notify_service.StopwatchChanged(ctx, doer)
	}

	notify_service.IssueChangeStatus(ctx, doer, commitID, issue, comment, true)

	return nil
}

// ReopenIssue reopen an issue.
// FIXME: If some issues dependent this one are closed, should we also reopen them?
func ReopenIssue(ctx context.Context, issue *issues_model.Issue, doer *user_model.User, commitID string) (err error) {
	ctx, span := tracer.Start(ctx, "issue_reopen", statusAttrs(ctx, issue, doer, commitID))
	defer func() { endStatusSpan(ctx, span, issue.ID, err) }()
	comment, err := issues_model.ReopenIssue(ctx, issue, doer)
	if err != nil {
		return err
	}

	notify_service.IssueChangeStatus(ctx, doer, commitID, issue, comment, false)

	return nil
}
