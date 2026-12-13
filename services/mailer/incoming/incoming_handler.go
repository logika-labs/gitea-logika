// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package incoming

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	issues_model "gitea.dev/models/issues"
	access_model "gitea.dev/models/perm/access"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/log"
	"gitea.dev/modules/logika"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/util"
	attachment_service "gitea.dev/services/attachment"
	"gitea.dev/services/context/upload"
	issue_service "gitea.dev/services/issue"
	incoming_payload "gitea.dev/services/mailer/incoming/payload"
	"gitea.dev/services/mailer/token"
	pull_service "gitea.dev/services/pull"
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

func (h *ReplyHandler) Handle(ctx context.Context, content *MailContent, doer *user_model.User, payload []byte) (err error) {
	ctx, span := logika.Tracer.Start(ctx, "incoming_mail_reply", trace.WithAttributes(
		attribute.Int64("incoming_mail_attachments_offered", int64(len(content.Attachments))),
	))
	outcome := "failed_no_doer"
	var canRead, locked bool
	attachmentsStored := 0
	var commentIssueID, commentPosterID int64
	defer func() {
		span.SetAttributes(
			attribute.String("outcome", outcome),
			attribute.Bool("incoming_mail_can_read", canRead),
			attribute.Bool("incoming_mail_issue_locked", locked),
			attribute.Int("incoming_mail_attachments_stored", attachmentsStored),
			attribute.Int64("incoming_mail_comment_issue_id", commentIssueID),
			attribute.Int64("incoming_mail_comment_poster_id", commentPosterID),
		)
		logika.Fail(span, err)
		span.End()
	}()

	if doer == nil {
		return util.NewInvalidArgumentErrorf("doer can't be nil")
	}
	span.SetAttributes(attribute.Int64("user_id", doer.ID))

	outcome = "failed_reference"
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
	span.SetAttributes(attribute.Int64("issue_id", issue.ID))

	if err := issue.LoadRepo(ctx); err != nil {
		return err
	}
	span.SetAttributes(attribute.Int64("repo_id", issue.Repo.ID))

	perm, err := access_model.GetDoerRepoPermission(ctx, issue.Repo, doer)
	if err != nil {
		return err
	}
	canRead = perm.CanReadIssuesOrPulls(issue.IsPull)
	locked = issue_service.IsLockedForDoer(issue, perm)

	if locked {
		log.Debug("can't write issue or pull")
		outcome = "skipped_locked"
		return nil
	}

	if !canRead {
		log.Debug("can't read issue or pull")
		outcome = "refused_no_read_permission"
		return nil
	}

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
					log.Info("Skipping disallowed attachment type: %s", attachment.Name)
					continue
				}
				if errors.Is(err, util.ErrContentTooLarge) {
					log.Info("Skipping attachment exceeding size limit: %s", attachment.Name)
					continue
				}

				outcome = "failed_attachment"
				return err
			}
			attachmentIDs = append(attachmentIDs, a.UUID)
		}
	}
	attachmentsStored = len(attachmentIDs)

	if content.Content == "" && len(attachmentIDs) == 0 {
		outcome = "skipped_empty"
		return nil
	}

	outcome = "failed_comment"
	var created *issues_model.Comment
	switch r := ref.(type) {
	case *issues_model.Issue:
		created, err = issue_service.CreateIssueComment(ctx, doer, issue.Repo, issue, content.Content, attachmentIDs)
		if err != nil {
			return fmt.Errorf("CreateIssueComment failed: %w", err)
		}
	case *issues_model.Comment:
		comment := r

		switch comment.Type {
		case issues_model.CommentTypeCode:
			created, err = pull_service.CreateCodeComment(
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
			created, err = issue_service.CreateIssueComment(ctx, doer, issue.Repo, issue, content.Content, attachmentIDs)
			if err != nil {
				return fmt.Errorf("CreateIssueComment failed: %w", err)
			}
		}
	}
	outcome = "commented"
	if created != nil {
		commentIssueID, commentPosterID = created.IssueID, created.PosterID
	}
	return nil
}

// UnsubscribeHandler handles unwatching issues/pulls
type UnsubscribeHandler struct{}

func (h *UnsubscribeHandler) Handle(ctx context.Context, _ *MailContent, doer *user_model.User, payload []byte) error {
	if doer == nil {
		return util.NewInvalidArgumentErrorf("doer can't be nil")
	}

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

		if !perm.CanReadIssuesOrPulls(issue.IsPull) {
			log.Debug("can't read issue or pull")
			return nil
		}

		return issues_model.CreateOrUpdateIssueWatch(ctx, doer.ID, issue.ID, false)
	}

	return fmt.Errorf("unsupported unsubscribe reference: %v", ref)
}
