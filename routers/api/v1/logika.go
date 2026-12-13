// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package v1

import (
	"net/http"

	auth_model "gitea.dev/models/auth"
	"gitea.dev/modules/logika"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// gate records an access decision as the event api_gate of the API's middleware: who asked, what they hold, and whether they got through.
// refusal is the status the middleware answers when allowed is false; the middleware answers it itself.
func gate(ctx *context.APIContext, event, name string, allowed bool, refusal int, attrs ...attribute.KeyValue) bool {
	outcome := "allowed"
	if !allowed {
		switch refusal {
		case http.StatusUnauthorized:
			outcome = "refused_unauthorized"
		case http.StatusForbidden:
			outcome = "refused_forbidden"
		case http.StatusNotFound:
			outcome = "refused_not_found"
		default:
			outcome = "refused_other"
		}
	}
	var doerID int64
	if ctx.Doer != nil {
		doerID = ctx.Doer.ID
	}
	attrs = append(attrs,
		attribute.String("api_gate", name),
		attribute.String("outcome", outcome),
		attribute.Bool("doer_is_signed", ctx.IsSigned),
		attribute.Int64("user_id", doerID),
		attribute.Bool("doer_is_site_admin", ctx.IsUserSiteAdmin()))
	if ctx.Repo != nil && ctx.Repo.Repository != nil {
		attrs = append(attrs, attribute.Int64("repo_id", ctx.Repo.Repository.ID))
	}
	// logika: ignore[dynamic-span-name] -- every caller passes the literal "api_gate"; the name argument says which gate decided
	_, span := logika.Tracer.Start(ctx, event, trace.WithAttributes(attrs...))
	span.End()
	return allowed
}

func scopeStrings(scopes []auth_model.AccessTokenScope) []string {
	out := make([]string, len(scopes))
	for i, scope := range scopes {
		out[i] = string(scope)
	}
	return out
}
