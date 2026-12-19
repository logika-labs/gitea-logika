// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package activities

import (
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/models/activities")

// endSpan closes a unit of work: a refusal (outcome refused_*) ends clean, any other error fails it.
func endSpan(span trace.Span, err error, outcome string) {
	if err != nil && !strings.HasPrefix(outcome, "refused_") {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		if outcome == "done" {
			outcome = "failed"
		}
	}
	span.SetAttributes(attribute.String("outcome", outcome))
	span.End()
}

func notificationStatusName(s NotificationStatus) string {
	switch s {
	case NotificationStatusUnread:
		return "unread"
	case NotificationStatusRead:
		return "read"
	case NotificationStatusPinned:
		return "pinned"
	default:
		return "unknown"
	}
}

func feedAttrs(opts GetFeedsOptions) []attribute.KeyValue {
	attrs := []attribute.KeyValue{
		attribute.Bool("feed_include_private", opts.IncludePrivate),
		attribute.Bool("feed_only_performed_by", opts.OnlyPerformedBy),
		attribute.Int("feed_page", opts.Page),
	}
	if opts.Actor != nil {
		attrs = append(attrs, attribute.Int64("actor_id", opts.Actor.ID), attribute.Bool("actor_is_admin", opts.Actor.IsAdmin))
	} else {
		attrs = append(attrs, attribute.Int64("actor_id", 0), attribute.Bool("actor_is_admin", false))
	}
	if opts.RequestedUser != nil {
		attrs = append(attrs, attribute.Int64("user_id", opts.RequestedUser.ID))
	}
	if opts.RequestedTeam != nil {
		attrs = append(attrs, attribute.Int64("team_id", opts.RequestedTeam.ID))
	}
	if opts.RequestedRepo != nil {
		attrs = append(attrs, attribute.Int64("repo_id", opts.RequestedRepo.ID))
	}
	return attrs
}
