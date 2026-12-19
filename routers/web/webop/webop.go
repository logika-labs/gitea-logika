// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package webop

import (
	"fmt"

	"gitea.dev/services/context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/routers/web/webop")

// Op is one web handler's unit of work, logged as a span closed with its outcome.
type Op struct {
	ctx     *context.Context
	span    trace.Span
	outcome string
	err     error
}

// StartWebOp opens the handler's span, nested under the request's. Defer End right after.
func StartWebOp(ctx *context.Context, name string, attrs ...attribute.KeyValue) *Op {
	_, span := tracer.Start(ctx, name, trace.WithAttributes(attrs...)) // logika: ignore[dynamic-span-name] -- registered helper: each caller passes its event name as a literal
	return &Op{ctx: ctx, span: span}
}

func (o *Op) SetWebAttrs(attrs ...attribute.KeyValue) {
	o.span.SetAttributes(attrs...)
}

// Outcome names how the unit of work ended; once failed, it stays failed.
func (o *Op) Outcome(outcome string) {
	if o.err == nil {
		o.outcome = outcome
	}
}

func (o *Op) HasOutcome() bool {
	return o.outcome != ""
}

// Fail marks the unit of work failed with its cause, whatever the handler answers.
func (o *Op) Fail(err error) {
	o.err = err
	o.outcome = "failed"
}

// Error records an error the handler recovered from: the span fails, its outcome stays as the handler names it.
func (o *Op) Error(err error) {
	o.span.RecordError(err)
	o.span.SetStatus(codes.Error, err.Error())
}

// End closes the span; a 5xx answer fails it even where the handler only called ctx.ServerError.
func (o *Op) End() {
	if status := o.ctx.WrittenStatus(); o.err == nil && status >= 500 {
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
