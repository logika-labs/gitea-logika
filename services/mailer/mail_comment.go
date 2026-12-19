// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package mailer

import (
	"context"

	activities_model "gitea.dev/models/activities"
	issues_model "gitea.dev/models/issues"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/container"
	"gitea.dev/modules/log"
	"gitea.dev/modules/setting"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// MailParticipantsComment sends new comment emails to repository watchers and mentioned people.
func MailParticipantsComment(ctx context.Context, c *issues_model.Comment, opType activities_model.ActionType, issue *issues_model.Issue, mentions []*user_model.User) error {
	if setting.MailService == nil {
		// No mail service configured
		return nil
	}

	content := c.Content
	if c.Type == issues_model.CommentTypePullRequestPush {
		content = ""
	}
	if err := mailIssueCommentToParticipants(ctx,
		&mailComment{
			Issue:      issue,
			Doer:       c.Poster,
			ActionType: opType,
			Content:    content,
			Comment:    c,
		}, mentions); err != nil {
		log.Error("mailIssueCommentToParticipants: %v", err)
	}
	return nil
}

// MailMentionsComment sends email to users mentioned in a code comment
func MailMentionsComment(ctx context.Context, pr *issues_model.PullRequest, c *issues_model.Comment, mentions []*user_model.User) (err error) {
	if setting.MailService == nil {
		// No mail service configured
		return nil
	}

	ctx, span := tracer.Start(ctx, "mail_compose", trace.WithAttributes(
		attribute.String("mail_kind", "code_comment_mentions"),
		attribute.Int64("repo_id", pr.Issue.RepoID),
		attribute.Int64("issue_id", pr.Issue.ID),
		attribute.Int64("actor_id", c.Poster.ID),
		attribute.String("mail_doer_preference", c.Poster.EmailNotificationsPreference),
		attribute.Bool("mail_doer_forced", false),
	))
	stats := newMailStats()
	stats.reasons = map[int64]string{}
	stats.doerID = c.Poster.ID
	stats.candidates = int64(len(mentions))
	ctx = context.WithValue(ctx, mailStatsKey{}, stats)
	var batchErr error // the error is logged, not returned
	defer func() {
		stats.finish(batchErr)
		span.SetAttributes(attribute.Bool("mail_doer_mailed", stats.doerMailed), attribute.Int64("mail_muted_mailed", stats.mutedMailed))
		stats.end(span)
	}()
	// only to tell whether a muted user is mailed: this path does not exclude them
	if ignorers, ignErr := repo_model.GetRepoIgnorersIDs(ctx, pr.Issue.RepoID); ignErr == nil {
		stats.markReason("muted", ignorers...)
	}

	visited := make(container.Set[int64], len(mentions)+1)
	visited.Add(c.Poster.ID)
	stats.markReason("doer", c.Poster.ID)
	if err = mailIssueCommentBatch(ctx,
		&mailComment{
			Issue:      pr.Issue,
			Doer:       c.Poster,
			ActionType: activities_model.ActionCommentPull,
			Content:    c.Content,
			Comment:    c,
		}, mentions, visited, true, nil, stats); err != nil {
		batchErr = err
		log.Error("mailIssueCommentBatch: %v", err)
	}
	return nil
}
