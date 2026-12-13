// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package utils

import (
	"fmt"
	"net/http"

	"gitea.dev/modules/logika"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// StartAction opens the span of an API handler that decides or changes something; EndAction closes it with how the
// handler answered.
func StartAction(ctx *context.APIContext, name string, attrs ...attribute.KeyValue) trace.Span {
	// logika: ignore[dynamic-span-name] -- the one helper that starts this package's decision spans; each caller passes its declared literal
	_, span := logika.Tracer.Start(ctx, name, trace.WithAttributes(attrs...))
	return span
}

// OutcomeOfStatus names how an API answer ended: a 4xx is a refusal of the client's request, a 5xx is ours.
func OutcomeOfStatus(status int) string {
	switch {
	case status >= 200 && status < 300:
		return "succeeded"
	case status >= 300 && status < 400:
		return "redirected"
	case status == http.StatusUnauthorized:
		return "refused_unauthorized"
	case status == http.StatusForbidden:
		return "refused_forbidden"
	case status == http.StatusNotFound:
		return "refused_not_found"
	case status == http.StatusMethodNotAllowed:
		return "refused_not_allowed"
	case status == http.StatusConflict:
		return "refused_conflict"
	case status == http.StatusUnprocessableEntity:
		return "refused_invalid"
	case status == http.StatusLocked:
		return "refused_locked"
	case status >= 500:
		return "error"
	}
	return "refused_other"
}

// EndAction ends span with the outcome and status the handler answered, a 5xx failing it.
func EndAction(ctx *context.APIContext, span trace.Span) {
	status := ctx.WrittenStatus()
	if status == 0 {
		status = http.StatusOK
	}
	outcome := OutcomeOfStatus(status)
	span.SetAttributes(attribute.String("outcome", outcome), attribute.Int("http_status", status))
	if outcome == "error" {
		logika.Fail(span, fmt.Errorf("answered %d", status))
	}
	span.End()
}
