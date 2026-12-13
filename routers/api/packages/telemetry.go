// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package packages

import (
	"gitea.dev/models/perm"
	"gitea.dev/modules/logika"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// accessDecision is one package_access event: every input the access decision read, then the outcome.
type accessDecision struct {
	span trace.Span
}

func startAccessDecision(ctx *context.Context, needed perm.AccessMode) accessDecision {
	var ownerID int64
	held := perm.AccessModeNone
	ownerPublic := false
	if ctx.Package != nil {
		ownerID = ctx.Package.Owner.ID
		held = ctx.Package.AccessMode
		ownerPublic = ctx.Package.Owner.Visibility.IsPublic()
	}
	var doerID int64
	if ctx.Doer != nil {
		doerID = ctx.Doer.ID
	}
	_, span := logika.Tracer.Start(ctx, "package_access", trace.WithAttributes(
		attribute.Int64("package_owner_id", ownerID),
		attribute.Int64("package_doer_id", doerID),
		attribute.Int("package_access_mode_needed", int(needed)),
		attribute.Int("package_access_mode_held", int(held)),
		attribute.Bool("package_doer_is_site_admin", ctx.IsUserSiteAdmin()),
		attribute.Bool("package_owner_is_public", ownerPublic),
	))
	return accessDecision{span: span}
}

// scope records the token the request carried; matched is whether its scope covers the mode asked for.
func (d accessDecision) scope(scope string, matched, publicOnly bool) {
	d.span.SetAttributes(
		attribute.String("package_token_scope", scope),
		attribute.Bool("package_token_scope_matched", matched),
		attribute.Bool("package_token_public_only", publicOnly),
	)
}

func (d accessDecision) end(outcome string, status int, err error) {
	logika.Fail(d.span, err)
	d.span.SetAttributes(attribute.String("outcome", outcome), attribute.Int("package_http_status", status))
	d.span.End()
}

// recordAuth emits the result of authenticating a package request: who it resolved to, or that it was refused.
func recordAuth(ctx *context.Context, methods int, err error) {
	outcome := "anonymous"
	var doerID int64
	switch {
	case err != nil:
		outcome = "refused_credentials"
	case ctx.Doer != nil:
		outcome = "authenticated"
		doerID = ctx.Doer.ID
	}
	_, span := logika.Tracer.Start(ctx, "package_auth", trace.WithAttributes(
		attribute.Int("package_auth_methods", methods),
		attribute.Int64("package_doer_id", doerID),
		attribute.String("outcome", outcome),
	))
	span.End()
}
