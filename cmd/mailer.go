// Copyright 2020 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"context"

	"gitea.dev/modules/private"
	"gitea.dev/modules/setting"

	"github.com/urfave/cli/v3"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

func runSendMail(ctx context.Context, c *cli.Command) (err error) {
	setting.MustInstalled()

	subject := c.String("title")
	confirmSkipped := c.Bool("force")
	body := c.String("content")
	ctx, span := tracer.Start(ctx, "admin_sendmail", trace.WithAttributes(
		attribute.Bool("mail_confirm_skipped", confirmSkipped),
		attribute.Int64("mail_subject_length", int64(len(subject))),
		attribute.Int64("mail_body_length", int64(len(body))),
	))
	var outcome string
	defer func() { endSpan(span, outcome, err) }()

	if !confirmSkipped {
		if len(body) == 0 {
			cprintln(c, "warning: Content is empty")
		}

		confirmed := confirm(c.Reader, c.Writer, "Proceed with sending email? [Y/n] ")
		span.SetAttributes(attribute.Bool("mail_confirmed", confirmed))
		if !confirmed {
			cprintln(c, "The mail was not sent")
			outcome = "skipped_not_confirmed"
			return nil
		}
	}

	respText, extra := private.SendEmail(ctx, subject, body, nil)
	if extra.HasError() {
		outcome = refusedByServer(span, extra)
		return handleCliResponseExtra(extra)
	}
	cprintf(c, "Sent %s email(s) to all users\n", respText.Text)
	return nil
}
