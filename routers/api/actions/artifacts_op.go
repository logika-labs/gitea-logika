// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package actions

import (
	"fmt"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/routers/api/actions")

// artifactOp is one artifact API handler's unit of work, logged as a span closed with its outcome.
type artifactOp struct {
	ctx     *ArtifactContext
	span    trace.Span
	outcome string
	err     error
}

// startArtifactOp opens the handler's span under the request's and makes it the context's current one. Defer end right after.
func (ctx *ArtifactContext) startArtifactOp(name string, attrs ...attribute.KeyValue) *artifactOp {
	_, span := tracer.Start(ctx, name, trace.WithAttributes(attrs...)) // logika: ignore[dynamic-span-name] -- registered helper: each caller passes its event name as a literal
	if task := ctx.ActionTask; task != nil {
		span.SetAttributes(attribute.Int64("task_id", task.ID))
		if task.Job != nil {
			span.SetAttributes(attribute.Int64("task_run_id", task.Job.RunID), attribute.Int64("task_run_attempt_id", task.Job.RunAttemptID))
		}
	}
	op := &artifactOp{ctx: ctx, span: span}
	ctx.op = op
	return op
}

// setArtifactAttrs adds values to the current handler's span, if any.
func (ctx *ArtifactContext) setArtifactAttrs(attrs ...attribute.KeyValue) {
	if ctx.op != nil {
		ctx.op.span.SetAttributes(attrs...)
	}
}

// artifactOutcome names how the current handler's unit of work ended; once failed, it stays failed.
func (ctx *ArtifactContext) artifactOutcome(outcome string) {
	if ctx.op != nil && ctx.op.err == nil {
		ctx.op.outcome = outcome
	}
}

// failArtifact fails the current handler's unit of work with its cause, whatever it answers.
func (ctx *ArtifactContext) failArtifact(err error) {
	if ctx.op != nil {
		ctx.op.err = err
		ctx.op.outcome = "failed"
	}
}

func (o *artifactOp) end() {
	o.ctx.op = nil
	status := o.ctx.WrittenStatus()
	if o.err == nil && status >= 500 && !strings.HasPrefix(o.outcome, "refused") {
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
