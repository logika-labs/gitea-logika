// Copyright 2021 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package mailer

import (
	"bytes"
	"context"
	"fmt"

	"gitea.dev/models/organization"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/log"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/templates"
	"gitea.dev/modules/translation"
	sender_service "gitea.dev/services/mailer/sender"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

const (
	mailNotifyCollaborator templates.TplName = "mail/repo/collaborator"
	mailRepoTransferNotify templates.TplName = "mail/repo/transfer"
)

// SendRepoTransferNotifyMail triggers a notification e-mail when a pending repository transfer was created
func SendRepoTransferNotifyMail(ctx context.Context, doer, newOwner *user_model.User, repo *repo_model.Repository) (err error) {
	if setting.MailService == nil {
		// No mail service configured
		return nil
	}
	_, span := tracer.Start(ctx, "mail_compose", trace.WithAttributes(
		attribute.String("mail_kind", "repo_transfer"),
		attribute.Int64("repo_id", repo.ID),
		attribute.Int64("actor_id", doer.ID),
		attribute.Int64("user_id", newOwner.ID),
	))
	stats := newMailStats()
	defer func() {
		stats.finish(err)
		stats.end(span)
	}()

	if newOwner.IsOrganization() {
		users, err := organization.GetUsersWhoCanCreateOrgRepo(ctx, newOwner.ID)
		if err != nil {
			return err
		}
		stats.candidates = int64(len(users))

		langMap := make(map[string][]*user_model.User)
		for _, user := range users {
			if !user.IsMailable() {
				stats.notMailable++
				continue
			}
			stats.accept(user.ID)
			langMap[user.Language] = append(langMap[user.Language], user)
		}

		for lang, tos := range langMap {
			if err := sendRepoTransferNotifyMailPerLang(lang, newOwner, doer, tos, repo, stats); err != nil {
				return err
			}
		}

		return nil
	}

	stats.candidates = 1
	if newOwner.IsTypeBot() {
		stats.notMailable++
		return nil
	}
	stats.accept(newOwner.ID)
	return sendRepoTransferNotifyMailPerLang(newOwner.Language, newOwner, doer, []*user_model.User{newOwner}, repo, stats)
}

// sendRepoTransferNotifyMail triggers a notification e-mail when a pending repository transfer was created for each language
func sendRepoTransferNotifyMailPerLang(lang string, newOwner, doer *user_model.User, emailTos []*user_model.User, repo *repo_model.Repository, stats *mailStats) error {
	var (
		locale  = translation.NewLocale(lang)
		content bytes.Buffer
	)

	destination := locale.TrString("mail.repo.transfer.to_you")
	subject := locale.TrString("mail.repo.transfer.subject_to_you", doer.DisplayName(), repo.FullName())
	if newOwner.IsOrganization() {
		destination = newOwner.DisplayName()
		subject = locale.TrString("mail.repo.transfer.subject_to", doer.DisplayName(), repo.FullName(), destination)
	}

	data := map[string]any{
		"locale":      locale,
		"Doer":        doer,
		"User":        repo.Owner,
		"Repo":        repo.FullName(),
		"Link":        repo.HTMLURL(),
		"Subject":     subject,
		"Language":    locale.Language(),
		"Destination": destination,
	}

	if err := LoadedTemplates().BodyTemplates.ExecuteTemplate(&content, string(mailRepoTransferNotify), data); err != nil {
		return err
	}

	for _, to := range emailTos {
		msg := sender_service.NewMessageFrom(to.EmailTo(), fromDisplayName(doer), setting.MailService.FromEmail, subject, content.String())
		msg.Info = fmt.Sprintf("UID: %d, repository pending transfer notification", newOwner.ID)

		stats.queued([]*sender_service.Message{msg})
		SendAsync(msg)
	}

	return nil
}

// SendCollaboratorMail sends mail notification to new collaborator.
func SendCollaboratorMail(u, doer *user_model.User, repo *repo_model.Repository) {
	if setting.MailService == nil {
		return
	}
	_, span := tracer.Start(context.Background(), "mail_compose", trace.WithAttributes(
		attribute.String("mail_kind", "collaborator_added"),
		attribute.Int64("repo_id", repo.ID),
		attribute.Int64("actor_id", doer.ID),
		attribute.Int64("user_id", u.ID),
	))
	stats := newMailStats()
	stats.candidates = 1
	var err error
	defer func() {
		stats.finish(err)
		stats.end(span)
	}()
	if !u.IsMailable() {
		stats.notMailable++
		return
	}
	stats.accept(u.ID)
	locale := translation.NewLocale(u.Language)
	repoName := repo.FullName()

	subject := locale.TrString("mail.repo.collaborator.added.subject", doer.DisplayName(), repoName)
	data := map[string]any{
		"locale":   locale,
		"Subject":  subject,
		"RepoName": repoName,
		"Link":     repo.HTMLURL(),
		"Language": locale.Language(),
	}

	var content bytes.Buffer

	if err = LoadedTemplates().BodyTemplates.ExecuteTemplate(&content, string(mailNotifyCollaborator), data); err != nil {
		log.Error("Template: %v", err)
		return
	}

	msg := sender_service.NewMessage(u.EmailTo(), subject, content.String())
	msg.Info = fmt.Sprintf("UID: %d, add collaborator", u.ID)

	stats.queued([]*sender_service.Message{msg})
	SendAsync(msg)
}
