// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package utils

import (
	gocontext "context"
	"errors"
	"fmt"
	"net/http"

	actions_model "gitea.dev/models/actions"
	"gitea.dev/models/db"
	"gitea.dev/modules/reqctx"
	"gitea.dev/modules/setting"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/util"
	"gitea.dev/modules/web"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/routers/api/v1")

type apiSpanKey struct{}

// APISpan is one API handler's unit of work, closed with its outcome on every exit.
type APISpan struct {
	ctx     *context.APIContext
	span    trace.Span
	prevCtx reqctx.RequestContext
	outcome string
	err     error
}

// ActorID is the API's actor: 0 when anonymous, negative for system users (Actions).
func ActorID(ctx *context.APIContext) int64 {
	if ctx.Doer == nil {
		return 0
	}
	return ctx.Doer.ID
}

// StartAPISpan opens the handler's span with the actor and the repository or organization the route resolved;
// the services it calls nest under it until End, deferred right after.
func StartAPISpan(ctx *context.APIContext, name string, attrs ...attribute.KeyValue) *APISpan {
	attrs = append(attrs, attribute.Int64("actor_id", ActorID(ctx)))
	if ctx.Repo != nil && ctx.Repo.Repository != nil {
		attrs = append(attrs, attribute.Int64("repo_id", ctx.Repo.Repository.ID), attribute.Int64("owner_id", ctx.Repo.Repository.OwnerID))
	}
	if ctx.Org != nil && ctx.Org.Organization != nil {
		attrs = append(attrs, attribute.Int64("org_id", ctx.Org.Organization.ID))
	}
	spanCtx, span := tracer.Start(ctx.RequestContext, name, trace.WithAttributes(attrs...)) // logika: ignore[dynamic-span-name] -- registered helper: each caller passes its event name as a literal
	s := &APISpan{ctx: ctx, span: span, prevCtx: ctx.RequestContext}
	if rc := reqctx.FromContext(gocontext.WithValue(spanCtx, apiSpanKey{}, s)); rc != nil {
		ctx.RequestContext = rc
	}
	return s
}

func (s *APISpan) LogAPIAttrs(attrs ...attribute.KeyValue) {
	s.span.SetAttributes(attrs...)
}

// Outcome names how the unit of work ended, overriding the one End derives from the answer.
func (s *APISpan) Outcome(outcome string) {
	s.outcome = outcome
}

// Fail marks the unit of work failed with its cause, whatever status the handler answers.
func (s *APISpan) Fail(err error) {
	s.err = err
}

// End closes the span: a 5xx answer or a panic fails it, a 4xx the handler didn't name is a refusal by its status.
func (s *APISpan) End() {
	defer func() { s.ctx.RequestContext = s.prevCtx }()
	if r := recover(); r != nil {
		s.span.RecordError(fmt.Errorf("panic: %v", r))
		s.span.SetStatus(codes.Error, "panic")
		s.span.SetAttributes(attribute.String("outcome", "failed"))
		s.span.End()
		panic(r)
	}
	status := s.ctx.Resp.WrittenStatus()
	if s.err == nil && status >= 500 {
		s.err = fmt.Errorf("answered HTTP %d", status)
	}
	outcome := s.outcome
	if s.err != nil {
		s.span.RecordError(s.err)
		s.span.SetStatus(codes.Error, s.err.Error())
		outcome = "failed"
	} else if outcome == "" {
		outcome = OutcomeOfStatus(status)
	}
	s.span.SetAttributes(attribute.String("outcome", outcome), attribute.Int64("http_status", int64(status)))
	s.span.End()
}

// OutcomeOfStatus names an answer the handler gave without naming its outcome.
func OutcomeOfStatus(status int) string {
	switch {
	case status < 300:
		return "done"
	case status < 400:
		return "redirected"
	case status == http.StatusUnauthorized:
		return "refused_unauthenticated"
	case status == http.StatusForbidden:
		return "refused_forbidden"
	case status == http.StatusNotFound:
		return "refused_not_found"
	case status == http.StatusConflict:
		return "refused_conflict"
	case status == http.StatusLocked:
		return "refused_locked"
	case status == http.StatusBadRequest, status == http.StatusUnprocessableEntity:
		return "refused_invalid"
	case status < 500:
		return "refused_other"
	}
	return "failed"
}

// LogAPIDecision logs a decision taken at once (an access check) as a moment under the request's span.
func LogAPIDecision(ctx *context.APIContext, name, outcome string, attrs ...attribute.KeyValue) {
	attrs = append(attrs, attribute.Int64("actor_id", ActorID(ctx)), attribute.String("outcome", outcome))
	_, span := tracer.Start(ctx, name, trace.WithAttributes(attrs...)) // logika: ignore[dynamic-span-name] -- registered helper: each caller passes its event name as a literal
	span.End()
}

// LogAPIDecisionError logs a decision that could not be taken because a lookup it needed failed.
func LogAPIDecisionError(ctx *context.APIContext, name string, err error, attrs ...attribute.KeyValue) {
	attrs = append(attrs, attribute.Int64("actor_id", ActorID(ctx)), attribute.String("outcome", "failed"))
	_, span := tracer.Start(ctx, name, trace.WithAttributes(attrs...)) // logika: ignore[dynamic-span-name] -- registered helper: each caller passes its event name as a literal
	span.RecordError(err)
	span.SetStatus(codes.Error, err.Error())
	span.End()
}

// LogCurrentAPIAttrs adds what a shared step learned to the handler span that called it.
func LogCurrentAPIAttrs(ctx *context.APIContext, attrs ...attribute.KeyValue) {
	if s, ok := ctx.Value(apiSpanKey{}).(*APISpan); ok {
		s.span.SetAttributes(attrs...)
	}
}

// CurrentAPISpan is the handler span a shared step runs under, so it can name the outcome it decided.
func CurrentAPISpan(ctx *context.APIContext) *APISpan {
	if s, ok := ctx.Value(apiSpanKey{}).(*APISpan); ok {
		return s
	}
	return &APISpan{ctx: ctx, span: trace.SpanFromContext(gocontext.Background()), prevCtx: ctx.RequestContext} // a no-op span: steps of read handlers log nothing
}

// LogListed logs what a list handler looked for and what it answered: the page asked for and applied,
// the rows it answered and the total it announced, and the filters and scope checks its caller adds.
func LogListed(ctx *context.APIContext, operation string, opts db.ListOptions, listed int, total int64, attrs ...attribute.KeyValue) {
	attrs = append(attrs,
		attribute.String("api_operation", operation),
		attribute.Int64("list_limit_requested", int64(ctx.FormInt("limit"))),
		attribute.Int64("list_page", int64(opts.Page)),
		attribute.Int64("list_page_size", int64(opts.PageSize)),
		attribute.Int64("list_page_size_max", int64(setting.API.MaxResponseItems)),
		attribute.Int64("listed_count", int64(listed)),
		attribute.Int64("listed_total", total))
	LogAPIDecision(ctx, "api_list_result", "listed", attrs...)
}

// LogRunner logs the runner the route names as stored, apart from the shared step that acts on it;
// suffix "_before" or "_after" says which side of the write it was read on.
func LogRunner(ctx *context.APIContext, runnerID int64, suffix string) {
	runner, err := actions_model.GetRunnerByID(ctx, runnerID)
	if err != nil && !errors.Is(err, util.ErrNotExist) {
		CurrentAPISpan(ctx).Fail(err)
		return
	}
	attrs := []attribute.KeyValue{attribute.Int64("runner_id", runnerID), attribute.Bool("runner_exists"+suffix, err == nil)}
	if err == nil {
		if suffix == "_before" {
			attrs = append(attrs, attribute.Int64("runner_owner_id", runner.OwnerID), attribute.Int64("runner_repo_id", runner.RepoID),
				attribute.Bool("runner_is_disabled", runner.IsDisabled))
		} else {
			attrs = append(attrs, attribute.Bool("runner_disabled_after", runner.IsDisabled))
		}
	}
	LogCurrentAPIAttrs(ctx, attrs...)
}

// LogRunnerDisabledRequested logs the disabled state a runner edit asks for, when it names one.
func LogRunnerDisabledRequested(ctx *context.APIContext) {
	if form := web.GetForm[*api.EditActionRunnerOption](ctx); form != nil && form.Disabled != nil {
		LogCurrentAPIAttrs(ctx, attribute.Bool("runner_disabled_requested", *form.Disabled))
	}
}

// LogRunnerToken logs the scope's latest registration token as stored after the route answered it.
func LogRunnerToken(ctx *context.APIContext, ownerID, repoID int64) {
	if ctx.Resp.WrittenStatus() != http.StatusOK {
		return
	}
	token, err := actions_model.GetLatestRunnerToken(ctx, ownerID, repoID)
	if err != nil {
		CurrentAPISpan(ctx).Fail(err)
		return
	}
	LogCurrentAPIAttrs(ctx, attribute.Int64("runner_token_id", token.ID), attribute.Int64("runner_token_owner_id", token.OwnerID),
		attribute.Int64("runner_token_repo_id", token.RepoID), attribute.Bool("runner_token_is_active", token.IsActive))
}
