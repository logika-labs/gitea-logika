// Copyright 2024 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package sender

import (
	"context"
	"errors"
	"io"

	"gitea.dev/modules/setting"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

type Sender interface {
	Send(from string, to []string, msg io.WriterTo) error
}

var Send = send

var tracer = otel.Tracer("gitea.dev/services/mailer/sender")

// spanSender is a Sender that logs what it negotiates with the mail server on the mail_send span
type spanSender interface {
	sendWithSpan(span trace.Span, from string, to []string, msg io.WriterTo) error
}

func senderKind(sender Sender) string {
	switch sender.(type) {
	case *SMTPSender:
		return "smtp"
	case *SendmailSender:
		return "sendmail"
	case *DummySender:
		return "dummy"
	}
	return "other"
}

func send(sender Sender, msg *Message) (err error) {
	_, span := tracer.Start(context.Background(), "mail_send", trace.WithAttributes(
		attribute.String("mail_protocol", setting.MailService.Protocol),
		attribute.String("mail_sender_kind", senderKind(sender)),
		attribute.Int64("mail_body_bytes", int64(len(msg.Body))),
	))
	outcome := "failed"
	defer func() {
		span.SetAttributes(attribute.String("outcome", outcome))
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()

	m := msg.ToMessage()
	froms := m.GetFrom()
	to, err := m.GetRecipients()
	if err != nil {
		return err
	}
	span.SetAttributes(attribute.Int64("mail_recipients", int64(len(to))), attribute.Int64("mail_from_count", int64(len(froms))))

	// TODO: implement sending from multiple addresses
	if len(froms) == 0 {
		// FIXME: no idea why sometimes the "froms" can be empty, need to figure out the root problem
		return errors.New("no FROM specified")
	}
	if ss, ok := sender.(spanSender); ok {
		err = ss.sendWithSpan(span, froms[0].Address, to, m)
	} else {
		err = sender.Send(froms[0].Address, to, m)
	}
	if err == nil {
		outcome = "sent"
	}
	return err
}
