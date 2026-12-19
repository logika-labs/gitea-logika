// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package context

import (
	"net/http"

	user_model "gitea.dev/models/user"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/services/context")

func endSpan(span trace.Span, err error) {
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.End()
}

// endSpanByStatus closes a middleware's span: a 5xx it wrote is ours, its cause logged where it was made.
func endSpanByStatus(span trace.Span, b *Base, outcome string) {
	status := b.WrittenStatus()
	if status >= http.StatusInternalServerError {
		outcome = "failed"
		span.SetStatus(codes.Error, http.StatusText(status))
	}
	span.SetAttributes(attribute.String("outcome", outcome))
	span.End()
}

func actorAttrs(doer *user_model.User) []attribute.KeyValue {
	if doer == nil {
		return []attribute.KeyValue{
			attribute.Int64("actor_id", 0),
			attribute.Bool("actor_is_admin", false),
			attribute.Bool("actor_is_restricted", false),
		}
	}
	return []attribute.KeyValue{
		attribute.Int64("actor_id", doer.ID),
		attribute.Bool("actor_is_admin", doer.IsAdmin),
		attribute.Bool("actor_is_restricted", doer.IsRestricted),
	}
}
