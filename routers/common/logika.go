// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package common

import (
	"context"

	"gitea.dev/modules/logika"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// recordRefusal notes a web request refused before any handler ran: by overload, maintenance mode or the anonymous
// block, with the inputs of that decision.
func recordRefusal(ctx context.Context, outcome string, httpStatus int, attrs ...attribute.KeyValue) {
	_, span := logika.Tracer.Start(ctx, "web_request_refused", trace.WithAttributes(append(attrs,
		attribute.String("outcome", outcome),
		attribute.Int("http_status", httpStatus))...))
	span.End()
}
