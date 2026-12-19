// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repotrace

import (
	stdctx "context"
	"fmt"
	"net/http"

	"gitea.dev/models/unit"
	"gitea.dev/modules/reqctx"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/routers/web/repo")

// Handler is one web repository handler's span, closed with its outcome by End
type Handler struct {
	ctx     *context.Context
	Span    trace.Span
	prev    reqctx.RequestContext
	outcome string
	err     error

	ignoreFormErrors bool
}

// StartRepoHandler opens the handler's span with the actor and the assigned repository;
// until End, what is called with ctx nests under it
func StartRepoHandler(ctx *context.Context, name string, attrs ...attribute.KeyValue) *Handler {
	base := []attribute.KeyValue{attribute.Int64("actor_id", DoerID(ctx))}
	if ctx.Doer != nil {
		base = append(base, attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin))
	}
	if ctx.Repo != nil && ctx.Repo.Repository != nil {
		base = append(base,
			attribute.Int64("repo_id", ctx.Repo.Repository.ID),
			attribute.Int64("owner_id", ctx.Repo.Repository.OwnerID),
		)
	}
	h := &Handler{ctx: ctx, prev: ctx.Base.RequestContext}
	// derived from the previous request context, not ctx itself, which would then resolve values through itself
	spanCtx, span := tracer.Start(h.prev, name, trace.WithAttributes(append(base, attrs...)...)) // logika: ignore[dynamic-span-name] -- helper: each caller passes its event's literal name
	h.Span = span
	spanCtx = stdctx.WithValue(spanCtx, handlerKey{}, h)
	if rc := reqctx.FromContext(spanCtx); rc != nil {
		ctx.Base.RequestContext = rc
	}
	return h
}

type handlerKey struct{}

// CurrentRepoHandler is the innermost handler span open on ctx, so a handler's steps can name its outcome;
// without one, what they log goes nowhere
func CurrentRepoHandler(ctx stdctx.Context) *Handler {
	if h, ok := ctx.Value(handlerKey{}).(*Handler); ok {
		return h
	}
	return Discard()
}

// Discard is a handler whose outcome and attributes go nowhere, for steps shared with handlers that don't log them
func Discard() *Handler {
	return &Handler{Span: trace.SpanFromContext(stdctx.Background())}
}

// Refuse ends the handler as a refusal of the client's own request
func (h *Handler) Refuse(reason string, attrs ...attribute.KeyValue) {
	h.outcome = "refused_" + reason
	h.Span.SetAttributes(attrs...)
}

// Outcome names how the handler ended when it isn't plain done or refused
func (h *Handler) Outcome(outcome string, attrs ...attribute.KeyValue) {
	h.outcome = outcome
	h.Span.SetAttributes(attrs...)
}

// IgnoreFormErrors keeps the bound form's validation errors from naming the outcome, for handlers that don't read them
func (h *Handler) IgnoreFormErrors() {
	h.ignoreFormErrors = true
}

// Fail records an error the handler answered or carried on from
func (h *Handler) Fail(err error) {
	if err != nil {
		h.err = err
	}
}

// End closes the span with its outcome: a 5xx answer or a recorded error fails it, a panic too
func (h *Handler) End() {
	if recovered := recover(); recovered != nil {
		h.Span.RecordError(fmt.Errorf("panic: %v", recovered))
		h.Span.SetStatus(codes.Error, "panic")
		h.Span.SetAttributes(attribute.String("outcome", "failed"))
		h.close()
		panic(recovered)
	}
	status := h.ctx.Resp.WrittenStatus()
	outcome := h.outcome
	switch {
	case h.err != nil || status >= http.StatusInternalServerError:
		outcome = "failed"
		if h.err != nil {
			h.Span.RecordError(h.err)
			h.Span.SetStatus(codes.Error, h.err.Error())
		} else {
			h.Span.SetStatus(codes.Error, fmt.Sprintf("answered %d", status))
		}
	case outcome != "":
	case h.ctx.Data["HasError"] == true && !h.ignoreFormErrors:
		outcome = "refused_invalid_form"
	case h.ctx.Flash != nil && h.ctx.Flash.ErrorMsg != "":
		outcome = "refused_flash_error"
	case status == http.StatusNotFound:
		outcome = "refused_not_found"
	case status == http.StatusForbidden || status == http.StatusUnauthorized:
		outcome = "refused_forbidden"
	case status >= http.StatusBadRequest:
		outcome = "refused_bad_request"
	default:
		outcome = "done"
	}
	h.Span.SetAttributes(attribute.String("outcome", outcome))
	h.close()
}

func (h *Handler) close() {
	h.ctx.Base.RequestContext = h.prev
	h.Span.End()
}

// DoerID is the signed-in actor's id, 0 when anonymous
func DoerID(ctx *context.Context) int64 {
	if ctx.Doer == nil {
		return 0
	}
	return ctx.Doer.ID
}

// UnitMode is the actor's strongest access mode over the given units of the assigned repository
func UnitMode(ctx *context.Context, unitTypes ...unit.Type) int64 {
	if ctx.Repo == nil || ctx.Repo.Repository == nil {
		return 0
	}
	var mode int64
	for _, unitType := range unitTypes {
		mode = max(mode, int64(ctx.Repo.Permission.UnitAccessMode(unitType)))
	}
	return mode
}

// RepoMode is the actor's access mode on the assigned repository as a whole
func RepoMode(ctx *context.Context) int64 {
	if ctx.Repo == nil || ctx.Repo.Repository == nil {
		return 0
	}
	return int64(ctx.Repo.Permission.AccessMode)
}

func repoState(ctx *context.Context, unitTypes []unit.Type, attrs []attribute.KeyValue) []attribute.KeyValue {
	if ctx.Repo == nil || ctx.Repo.Repository == nil {
		return attrs
	}
	base := []attribute.KeyValue{
		attribute.Int64("repo_access_mode", RepoMode(ctx)),
		attribute.Bool("repo_is_archived", ctx.Repo.Repository.IsArchived),
	}
	if len(unitTypes) > 0 {
		base = append(base, attribute.Int64("unit_access_mode", UnitMode(ctx, unitTypes...)))
	}
	return append(base, attrs...)
}

// StartPageView opens repo_page_view for a handler showing the given units' content
func StartPageView(ctx *context.Context, page string, unitTypes ...unit.Type) *Handler {
	return StartRepoHandler(ctx, "repo_page_view", repoState(ctx, unitTypes, []attribute.KeyValue{attribute.String("repo_page", page)})...)
}

// StartCodeWrite opens repo_code_write for a handler changing branches, tags or files
func StartCodeWrite(ctx *context.Context, action string, attrs ...attribute.KeyValue) *Handler {
	return StartRepoHandler(ctx, "repo_code_write", repoState(ctx, []unit.Type{unit.TypeCode}, append([]attribute.KeyValue{attribute.String("code_action", action)}, attrs...))...)
}

// StartReleaseWrite opens release_write for a handler changing releases or tags
func StartReleaseWrite(ctx *context.Context, action string, attrs ...attribute.KeyValue) *Handler {
	return StartRepoHandler(ctx, "release_write", repoState(ctx, []unit.Type{unit.TypeReleases}, append([]attribute.KeyValue{
		attribute.String("release_action", action),
		attribute.Int64("code_access_mode", UnitMode(ctx, unit.TypeCode)),
	}, attrs...))...)
}

// StartWikiWrite opens wiki_write for a handler changing wiki pages
func StartWikiWrite(ctx *context.Context, action string, attrs ...attribute.KeyValue) *Handler {
	return StartRepoHandler(ctx, "wiki_write", repoState(ctx, []unit.Type{unit.TypeWiki}, append([]attribute.KeyValue{attribute.String("wiki_action", action)}, attrs...))...)
}

// StartSettingWrite opens repo_setting_write for a settings handler
func StartSettingWrite(ctx *context.Context, action string, attrs ...attribute.KeyValue) *Handler {
	return StartRepoHandler(ctx, "repo_setting_write", repoState(ctx, nil, append([]attribute.KeyValue{attribute.String("setting_action", action)}, attrs...))...)
}

// StartActionsWrite opens actions_run_write for a handler acting on workflow runs, jobs or artifacts
func StartActionsWrite(ctx *context.Context, action string, attrs ...attribute.KeyValue) *Handler {
	return StartRepoHandler(ctx, "actions_run_write", repoState(ctx, []unit.Type{unit.TypeActions}, append([]attribute.KeyValue{attribute.String("actions_action", action)}, attrs...))...)
}

// StartUserAction opens repo_user_action for a handler acting on a repository for the actor: star, watch, fork, create, transfer
func StartUserAction(ctx *context.Context, action string, attrs ...attribute.KeyValue) *Handler {
	return StartRepoHandler(ctx, "repo_user_action", repoState(ctx, nil, append([]attribute.KeyValue{attribute.String("user_action", action)}, attrs...))...)
}
