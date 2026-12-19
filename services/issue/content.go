// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package issue

import (
	"context"

	issues_model "gitea.dev/models/issues"
	user_model "gitea.dev/models/user"
	notify_service "gitea.dev/services/notify"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// ChangeContent changes issue content, as the given user.
func ChangeContent(ctx context.Context, issue *issues_model.Issue, doer *user_model.User, content string, contentVersion int) (err error) {
	ctx, span := tracer.Start(ctx, "issue_edit", trace.WithAttributes(
		attribute.String("issue_edit_field", "content"),
		attribute.Int64("issue_id", issue.ID),
		attribute.Int64("repo_id", issue.RepoID),
		attribute.Bool("is_pull", issue.IsPull),
	))
	defer func() {
		span.SetAttributes(attribute.String("outcome", writeOutcome(span, err)))
		span.End()
	}()
	if err := issue.LoadRepo(ctx); err != nil {
		return err
	}
	span.SetAttributes(blockAttrs(ctx, doer, issue.PosterID, issue.Repo.OwnerID)...)

	if err := refusedIfBlocked(ctx, span, doer, issue.PosterID, issue.Repo); err != nil {
		return err
	}

	oldContent := issue.Content

	if err := issues_model.ChangeIssueContent(ctx, issue, doer, content, contentVersion); err != nil {
		return err
	}

	notify_service.IssueChangeContent(ctx, doer, issue, oldContent)

	return nil
}
