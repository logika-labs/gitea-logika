// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package private

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"gitea.dev/modules/private"
	gitea_context "gitea.dev/services/context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/routers/private")

// privateOp is one internal API handler's unit of work, logged as a span closed with its outcome.
type privateOp struct {
	ctx     *gitea_context.PrivateContext
	spanCtx context.Context
	span    trace.Span
	outcome string
	err     error

	refusedAs500 bool
}

// startPrivateOp opens the handler's span under the request's. Defer end right after.
func startPrivateOp(ctx *gitea_context.PrivateContext, name string, attrs ...attribute.KeyValue) *privateOp {
	spanCtx, span := tracer.Start(ctx, name, trace.WithAttributes(attrs...)) // logika: ignore[dynamic-span-name] -- registered helper: each caller passes its event name as a literal
	return &privateOp{ctx: ctx, spanCtx: spanCtx, span: span}
}

func (o *privateOp) setPrivateAttrs(attrs ...attribute.KeyValue) {
	o.span.SetAttributes(attrs...)
}

func (o *privateOp) setPrivateOutcome(outcome string) {
	o.outcome = outcome
	o.span.SetAttributes(attribute.String("outcome", outcome))
}

// refusePrivatef refuses the caller's request with the given outcome.
func (o *privateOp) refusePrivatef(outcome string, status int, format string, args ...any) {
	o.setPrivateOutcome(outcome)
	o.refusedAs500 = status >= 500
	o.ctx.PrivateUserErrorf(status, format, args...)
}

// failPrivatef fails the unit of work with its cause and answers 500.
func (o *privateOp) failPrivatef(format string, args ...any) {
	s := fmt.Sprintf(format, args...)
	o.err = errors.New(s)
	o.setPrivateOutcome("failed")
	o.ctx.PrivateInternalErrorf("%s", s)
}

// refusePrivateAs500 refuses the caller's own input on an endpoint whose clients expect it answered as 500.
func (o *privateOp) refusePrivateAs500(outcome, msg string) {
	o.setPrivateOutcome(outcome)
	o.refusedAs500 = true
	o.ctx.JSON(http.StatusInternalServerError, private.Response{Err: msg})
}

// recordPrivateError keeps a failure the handler carries on from, so the span still shows it.
func (o *privateOp) recordPrivateError(err error) {
	o.span.RecordError(err)
	o.span.SetStatus(codes.Error, err.Error())
}

func (o *privateOp) end() {
	if status := o.ctx.WrittenStatus(); o.err == nil && status >= 500 && !o.refusedAs500 {
		o.err = fmt.Errorf("answered HTTP %d", status)
		o.outcome = "failed"
	}
	if o.err != nil {
		o.span.RecordError(o.err)
		o.span.SetStatus(codes.Error, o.err.Error())
	}
	if o.outcome == "" {
		o.outcome = "unlabelled" // an exit no branch named: the event's outcome rule fires on it
	}
	o.span.SetAttributes(attribute.String("outcome", o.outcome))
	o.span.End()
}
