// Copyright 2014 The Gogs Authors. All rights reserved.
// Copyright 2017 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package mailer

import (
	"context"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"gitea.dev/modules/graceful"
	"gitea.dev/modules/log"
	"gitea.dev/modules/logika"
	"gitea.dev/modules/queue"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/templates"
	sender_service "gitea.dev/services/mailer/sender"
	notify_service "gitea.dev/services/notify"
)

var mailQueue *queue.WorkerPoolQueue[*sender_service.Message]

// sender sender for sending mail synchronously
var sender sender_service.Sender

// NewContext start mail queue service
func NewContext(ctx context.Context) {
	// Need to check if mailQueue is nil because in during reinstall (user had installed
	// before but switched install lock off), this function will be called again
	// while mail queue is already processing tasks, and produces a race condition.
	if setting.MailService == nil || mailQueue != nil {
		return
	}

	if setting.Service.EnableNotifyMail {
		notify_service.RegisterNotifier(NewNotifier())
	}

	switch setting.MailService.Protocol {
	case "sendmail":
		sender = &sender_service.SendmailSender{}
	case "dummy":
		sender = &sender_service.DummySender{}
	default:
		sender = &sender_service.SMTPSender{}
	}

	_ = templates.MailRenderer()

	mailQueue = queue.CreateSimpleQueue(graceful.GetManager().ShutdownContext(), "mail", func(items ...*sender_service.Message) []*sender_service.Message {
		for _, msg := range items {
			sendQueuedMessage(graceful.GetManager().ShutdownContext(), msg)
		}
		return nil
	})
	if mailQueue == nil {
		log.Fatal("Unable to create mail queue")
	}
	go graceful.GetManager().RunWithCancel(mailQueue)
}

func sendQueuedMessage(ctx context.Context, msg *sender_service.Message) {
	gomailMsg := msg.ToMessage()
	recipients, recipientsErr := gomailMsg.GetRecipients()
	_, span := logika.Tracer.Start(ctx, "mail_send", trace.WithAttributes(
		attribute.String("mail_protocol", string(setting.MailService.Protocol)),
		attribute.Int("mail_recipients", len(recipients)),
		attribute.Bool("mail_from_present", len(gomailMsg.GetFrom()) > 0),
	))
	defer span.End()

	log.Trace("New e-mail sending request %s: %s", gomailMsg.GetGenHeader("To"), msg.Info)
	if err := sender_service.Send(sender, msg); err != nil {
		span.SetAttributes(attribute.String("outcome", "failed_send"))
		if recipientsErr != nil {
			span.SetAttributes(attribute.String("outcome", "failed_recipients"))
		} else if len(gomailMsg.GetFrom()) == 0 {
			span.SetAttributes(attribute.String("outcome", "failed_no_from"))
		}
		logika.Fail(span, err)
		log.Error("Failed to send emails %s: %s - %v", gomailMsg.GetGenHeader("To"), msg.Info, err)
		return
	}
	span.SetAttributes(attribute.String("outcome", "sent"))
	log.Trace("E-mails sent %s: %s", gomailMsg.GetGenHeader("To"), msg.Info)
}

// SendAsync send emails asynchronously (make it mockable)
var SendAsync = sendAsync

func sendAsync(msgs ...*sender_service.Message) {
	if setting.MailService == nil {
		log.Error("Mailer: SendAsync is being invoked but mail service hasn't been initialized")
		return
	}

	go func() {
		_, span := logika.Tracer.Start(context.Background(), "mail_queue", trace.WithNewRoot())
		defer span.End()
		pushed, failed := 0, 0
		for _, msg := range msgs {
			if err := mailQueue.Push(msg); err != nil {
				failed++
				logika.Fail(span, err)
				continue
			}
			pushed++
		}
		outcome := "queued"
		if failed > 0 {
			outcome = "partly_queued"
		}
		span.SetAttributes(
			attribute.String("outcome", outcome),
			attribute.Int("mail_messages_requested", len(msgs)),
			attribute.Int("mail_messages_pushed", pushed),
			attribute.Int("mail_messages_push_failed", failed),
		)
	}()
}
