// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package private

import (
	"fmt"

	"gitea.dev/modules/logika"
	gitea_context "gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// checkSpan is the span of one internal decision (a push ref's check, a key's serv lookup) and what it answers:
// user refusals end it with their outcome, internal errors end it failed.
type checkSpan struct {
	ctx     *gitea_context.PrivateContext
	span    trace.Span
	outcome string
}

func startCheck(ctx *gitea_context.PrivateContext, name string, attrs ...attribute.KeyValue) *checkSpan {
	// logika: ignore[dynamic-span-name] -- the one helper that starts this package's decision spans; each caller passes its declared literal
	_, span := logika.Tracer.Start(ctx, name, trace.WithAttributes(attrs...))
	return &checkSpan{ctx: ctx, span: span, outcome: "allowed"}
}

func (s *checkSpan) set(attrs ...attribute.KeyValue) { s.span.SetAttributes(attrs...) }

// refuse answers the client with its own mistake or missing right, as an outcome and not as an error
func (s *checkSpan) refuse(outcome string, status int, format string, args ...any) {
	s.outcome = outcome
	s.ctx.PrivateUserErrorf(status, format, args...)
}

// internal answers 500 and records it on the span
func (s *checkSpan) internal(format string, args ...any) {
	s.outcome = "error"
	logika.Fail(s.span, fmt.Errorf(format, args...))
	s.ctx.PrivateInternalErrorf(format, args...)
}

func (s *checkSpan) end() {
	s.span.SetAttributes(attribute.String("outcome", s.outcome))
	s.span.End()
}
