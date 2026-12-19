// Copyright 2020 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package private

import (
	stdCtx "context"
	"fmt"
	"net/http"
	"strconv"

	"gitea.dev/models/db"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/json"
	"gitea.dev/modules/private"
	"gitea.dev/modules/setting"
	"gitea.dev/services/context"
	"gitea.dev/services/mailer"
	sender_service "gitea.dev/services/mailer/sender"

	"go.opentelemetry.io/otel/attribute"
)

// SendEmail pushes messages to mail queue
//
// It doesn't wait before each message will be processed
func SendEmail(ctx *context.PrivateContext) {
	op := startPrivateOp(ctx, "private_send_mail")
	defer op.end()
	if setting.MailService == nil {
		op.failPrivatef("Mail service is not enabled.")
		return
	}

	var mail private.Email
	rd := ctx.Req.Body
	defer rd.Close()

	if err := json.NewDecoder(rd).Decode(&mail); err != nil {
		op.refusePrivateAs500("refused_invalid_request", fmt.Sprintf("JSON Decode failed: %v", err))
		return
	}
	op.setPrivateAttrs(attribute.Bool("mail_to_all", len(mail.To) == 0), attribute.Int("mail_recipients_requested", len(mail.To)))

	var emails []string
	if len(mail.To) > 0 {
		for _, uname := range mail.To {
			user, err := user_model.GetUserByName(ctx, uname)
			if err != nil {
				if user_model.IsErrUserNotExist(err) {
					op.refusePrivateAs500("refused_unknown_user", fmt.Sprintf("Failed to get user information: %v", err))
					return
				}
				op.failPrivatef("Failed to get user information: %v", err)
				return
			}

			if user != nil && len(user.Email) > 0 {
				emails = append(emails, user.Email)
			}
		}
	} else {
		err := db.Iterate(ctx, nil, func(ctx stdCtx.Context, user *user_model.User) error {
			if len(user.Email) > 0 && user.IsActive {
				emails = append(emails, user.Email)
			}
			return nil
		})
		if err != nil {
			op.failPrivatef("Failed to find users: %v", err)
			return
		}
		activeWithEmail, err := db.GetEngine(ctx).Where("type = ? AND is_active = ? AND email <> ?", user_model.UserTypeIndividual, true, "").Count(new(user_model.User))
		if err != nil {
			op.recordPrivateError(fmt.Errorf("count active users with email: %w", err))
		} else {
			op.setPrivateAttrs(attribute.Int64("mail_active_users_with_email", activeWithEmail))
		}
	}

	op.setPrivateAttrs(attribute.Int("mail_queued", len(emails)))
	op.setPrivateOutcome("queued")
	sendEmail(ctx, mail.Subject, mail.Message, emails)
}

func sendEmail(ctx *context.PrivateContext, subject, message string, to []string) {
	for _, email := range to {
		msg := sender_service.NewMessage(email, subject, message)
		mailer.SendAsync(msg)
	}

	wasSent := strconv.Itoa(len(to))

	ctx.PlainText(http.StatusOK, wasSent)
}
