// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package incoming

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	issues_model "gitea.dev/models/issues"
	access_model "gitea.dev/models/perm/access"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/log"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/util"
	attachment_service "gitea.dev/services/attachment"
	"gitea.dev/services/context/upload"
	issue_service "gitea.dev/services/issue"
	incoming_payload "gitea.dev/services/mailer/incoming/payload"
	"gitea.dev/services/mailer/token"
	pull_service "gitea.dev/services/pull"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

type MailHandler interface {
	Handle(ctx context.Context, content *MailContent, doer *user_model.User, payload []byte) error
}

var handlers = map[token.HandlerType]MailHandler{
	token.ReplyHandlerType:       &ReplyHandler{},
	token.UnsubscribeHandlerType: &UnsubscribeHandler{},
}

// ReplyHandler handles incoming emails to create a reply from them
type ReplyHandler struct{}

func (h *ReplyHandler) Handle(ctx context.Context, content *MailContent, doer *user_model.User, payload []byte) error {
	if doer == nil {
		return util.NewInvalidArgumentErrorf("doer can't be nil")
	}
	span := trace.SpanFromContext(ctx)
	handlerOutcome := "failed"
	defer func() { span.SetAttributes(attribute.String("mail_handler_outcome", handlerOutcome)) }()
	span.SetAttributes(attribute.Int64("mail_content_length", int64(len(content.Content))), attribute.Int64("mail_attachments_in", int64(len(content.Attachments))))

	ref, err := incoming_payload.GetReferenceFromPayload(ctx, payload)
	if err != nil {
		return err
	}

	var issue *issues_model.Issue

	switch r := ref.(type) {
	case *issues_model.Issue:
		issue = r
	case *issues_model.Comment:
		comment := r

		if err := comment.LoadIssue(ctx); err != nil {
			return err
		}

		issue = comment.Issue
	default:
		return util.NewInvalidArgumentErrorf("unsupported reply reference: %v", ref)
	}

	if err := issue.LoadRepo(ctx); err != nil {
		return err
	}

	perm, err := access_model.GetDoerRepoPermission(ctx, issue.Repo, doer)
	if err != nil {
		return err
	}
	span.SetAttributes(
		attribute.Int64("repo_id", issue.RepoID),
		attribute.Int64("issue_id", issue.ID),
		attribute.Bool("mail_issue_locked", issue.IsLocked),
		attribute.Bool("mail_doer_can_read", perm.CanReadIssuesOrPulls(issue.IsPull)),
		attribute.Bool("mail_doer_can_write", perm.CanWriteIssuesOrPulls(issue.IsPull)),
	)

	if issue_service.IsLockedForDoer(issue, perm) {
		handlerOutcome = "skipped_locked"
		log.Debug("can't write issue or pull")
		return nil
	}

	if !perm.CanReadIssuesOrPulls(issue.IsPull) {
		handlerOutcome = "skipped_no_permission"
		log.Debug("can't read issue or pull")
		return nil
	}
	var attachmentsSkipped int64
	defer func() { span.SetAttributes(attribute.Int64("mail_attachments_skipped", attachmentsSkipped)) }()

	attachmentIDs := make([]string, 0, len(content.Attachments))
	if setting.Attachment.Enabled {
		for _, attachment := range content.Attachments {
			attachmentBuf := bytes.NewReader(attachment.Content)
			uploaderFile := attachment_service.NewLimitedUploaderKnownSize(attachmentBuf, attachmentBuf.Size())
			a, err := attachment_service.UploadAttachmentForIssue(ctx, uploaderFile, &repo_model.Attachment{
				Name:       attachment.Name,
				UploaderID: doer.ID,
				RepoID:     issue.Repo.ID,
			})
			if err != nil {
				if upload.IsErrFileTypeForbidden(err) {
					attachmentsSkipped++
					log.Info("Skipping disallowed attachment type: %s", attachment.Name)
					continue
				}
				if errors.Is(err, util.ErrContentTooLarge) {
					attachmentsSkipped++
					log.Info("Skipping attachment exceeding size limit: %s", attachment.Name)
					continue
				}

				return err
			}
			attachmentIDs = append(attachmentIDs, a.UUID)
		}
	}

	span.SetAttributes(attribute.Int64("mail_attachments_added", int64(len(attachmentIDs))), attribute.Bool("mail_attachments_enabled", setting.Attachment.Enabled))
	if content.Content == "" && len(attachmentIDs) == 0 {
		handlerOutcome = "skipped_empty"
		return nil
	}

	switch r := ref.(type) {
	case *issues_model.Issue:
		_, err := issue_service.CreateIssueComment(ctx, doer, issue.Repo, issue, content.Content, attachmentIDs)
		if err != nil {
			return fmt.Errorf("CreateIssueComment failed: %w", err)
		}
	case *issues_model.Comment:
		comment := r

		switch comment.Type {
		case issues_model.CommentTypeCode:
			_, err := pull_service.CreateCodeComment(
				ctx,
				doer,
				nil,
				issue,
				comment.Line,
				content.Content,
				comment.TreePath,
				false, // not pending review but a single review
				comment.ReviewID,
				"",
				attachmentIDs,
			)
			if err != nil {
				return fmt.Errorf("CreateCodeComment failed: %w", err)
			}
		default:
			_, err := issue_service.CreateIssueComment(ctx, doer, issue.Repo, issue, content.Content, attachmentIDs)
			if err != nil {
				return fmt.Errorf("CreateIssueComment failed: %w", err)
			}
		}
	}
	handlerOutcome = "commented"
	return nil
}

// UnsubscribeHandler handles unwatching issues/pulls
type UnsubscribeHandler struct{}

func (h *UnsubscribeHandler) Handle(ctx context.Context, _ *MailContent, doer *user_model.User, payload []byte) error {
	if doer == nil {
		return util.NewInvalidArgumentErrorf("doer can't be nil")
	}
	span := trace.SpanFromContext(ctx)
	handlerOutcome := "failed"
	defer func() { span.SetAttributes(attribute.String("mail_handler_outcome", handlerOutcome)) }()

	ref, err := incoming_payload.GetReferenceFromPayload(ctx, payload)
	if err != nil {
		return err
	}

	switch r := ref.(type) {
	case *issues_model.Issue:
		issue := r

		if err := issue.LoadRepo(ctx); err != nil {
			return err
		}

		perm, err := access_model.GetDoerRepoPermission(ctx, issue.Repo, doer)
		if err != nil {
			return err
		}
		span.SetAttributes(
			attribute.Int64("repo_id", issue.RepoID),
			attribute.Int64("issue_id", issue.ID),
			attribute.Bool("mail_doer_can_read", perm.CanReadIssuesOrPulls(issue.IsPull)),
		)

		if !perm.CanReadIssuesOrPulls(issue.IsPull) {
			handlerOutcome = "skipped_no_permission"
			log.Debug("can't read issue or pull")
			return nil
		}

		if err := issues_model.CreateOrUpdateIssueWatch(ctx, doer.ID, issue.ID, false); err != nil {
			return err
		}
		handlerOutcome = "unsubscribed"
		return nil
	}

	return fmt.Errorf("unsupported unsubscribe reference: %v", ref)
}
