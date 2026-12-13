// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"errors"

	"gitea.dev/modules/logika"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// Unit is the span of one repository page handler. It closes with the response's HTTP status and the outcome the
// handler named, and records a failure for every answer in the 5xx range.
type Unit struct {
	ctx     *context.Context
	span    trace.Span
	outcome string
}

// BeginUnit opens the event name for the request in ctx; the handler defers End.
func BeginUnit(ctx *context.Context, name string, attrs ...attribute.KeyValue) *Unit {
	// logika: ignore[dynamic-span-name] -- every caller passes its event name as a literal
	_, span := logika.Tracer.Start(ctx, name, trace.WithAttributes(attrs...))
	return &Unit{ctx: ctx, span: span}
}

// Set adds what the handler learned along the way.
func (u *Unit) Set(attrs ...attribute.KeyValue) { u.span.SetAttributes(attrs...) }

// Outcome names how the handler is ending; the last call before End wins.
func (u *Unit) Outcome(outcome string) { u.outcome = outcome }

// Fail records an error the handler is answering or carrying on from.
func (u *Unit) Fail(err error) { logika.Fail(u.span, err) }

// End closes the span with the outcome and the response status.
func (u *Unit) End() {
	status := u.ctx.Resp.WrittenStatus()
	if status == 0 {
		status = 200
	}
	outcome := u.outcome
	if outcome == "" {
		switch {
		case status >= 500:
			outcome = "error"
		case status == 404:
			outcome = "refused_not_found"
		case status >= 400:
			outcome = "refused"
		default:
			outcome = "completed"
		}
	}
	if status >= 500 {
		u.Fail(errors.New("answered " + outcome))
	}
	u.span.SetAttributes(attribute.String("outcome", outcome), attribute.Int64("response_http_status", int64(status)))
	u.span.End()
}

// DoerID is the signed-in user's id, 0 for none.
func DoerID(ctx *context.Context) int64 {
	if ctx.Doer == nil {
		return 0
	}
	return ctx.Doer.ID
}

// RepoID is the repository's id, 0 when the request has none.
func RepoID(ctx *context.Context) int64 {
	if ctx.Repo == nil || ctx.Repo.Repository == nil {
		return 0
	}
	return ctx.Repo.Repository.ID
}
