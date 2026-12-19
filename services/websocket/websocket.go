// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package websocket

import (
	"bytes"
	"context"

	user_model "gitea.dev/models/user"
	"gitea.dev/modules/json"
	"gitea.dev/modules/setting"
	notify_service "gitea.dev/services/notify"
	"gitea.dev/services/pubsub"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/services/websocket")

type wsNotifier struct {
	notify_service.NullNotifier
}

var _ notify_service.Notifier = &wsNotifier{}

func Init() error {
	// the pubsub broker must be ready before the notifier starts publishing to it
	if err := pubsub.Init(); err != nil {
		return err
	}
	notify_service.RegisterNotifier(&wsNotifier{})
	return nil
}

func UserData(ctx context.Context, user *user_model.User) (data [][]byte) {
	for _, event := range [][]byte{notificationCountEvent(ctx, user.ID), stopwatchesEvent(ctx, user)} {
		if event != nil {
			data = append(data, event)
		}
	}
	return data
}

func EventForSession(brokerPayload []byte, sessionID string) []byte {
	target, eventData, _ := bytes.Cut(brokerPayload, []byte("\n"))
	if len(target) > 0 && string(target) != sessionID {
		return nil
	}
	return eventData
}

// makeEventMessage prefixes the client JSON with its target session, empty for all sessions.
func makeEventMessage(eventType, targetSession string, eventData any) []byte {
	buf := bytes.NewBufferString(targetSession + "\n")
	err := json.MarshalWriteRelaxed(buf, &struct {
		EventType string `json:"eventType"`
		EventData any    `json:"eventData,omitzero"`
	}{eventType, eventData})
	if err != nil {
		setting.PanicInDevOrTesting("websocket: marshal event: %v", err)
		return nil
	}
	return buf.Bytes()
}

func publishUserEvent(ctx context.Context, userID int64, eventType string, build func(ctx context.Context) []byte) {
	ctx, span := tracer.Start(ctx, "ws_publish", trace.WithAttributes(
		attribute.Int64("user_id", userID),
		attribute.String("ws_event_type", eventType),
	))
	outcome := "skipped_no_subscribers"
	defer func() {
		span.SetAttributes(attribute.String("outcome", outcome))
		span.End()
	}()
	topic := pubsub.UserTopic(userID)
	if !pubsub.DefaultBroker.HasTopicSubscribers(topic) {
		return
	}
	event := build(ctx)
	span.SetAttributes(attribute.Int64("ws_event_bytes", int64(len(event))))
	if event == nil {
		outcome = "skipped_empty"
		return
	}
	pubsub.DefaultBroker.Publish(topic, event)
	outcome = "published"
}
