// Copyright 2018 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package context

import (
	"context"
	"net/http"
	"slices"

	auth_model "gitea.dev/models/auth"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unit"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// isOwnerHidden reports whether repo's owner is not publicly visible (a limited or private owner), so
// the owner's repositories must be hidden from callers that may only reach genuinely public resources.
func isOwnerHidden(ctx context.Context, repo *repo_model.Repository) bool {
	if err := repo.LoadOwner(ctx); err != nil || repo.Owner == nil {
		return true // fail closed if the owner visibility can't be determined
	}
	return !repo.Owner.Visibility.IsPublic()
}

// publicOnlyTokenDeniedRepo reports whether a public-only API token must be denied access to
// repo. A public-only token may only reach genuinely public resources, so it is denied for
// private repos and for repos owned by a non-public (limited or private) owner.
func publicOnlyTokenDeniedRepo(ctx context.Context, repo *repo_model.Repository) bool {
	if repo == nil {
		return false
	}
	return repo.IsPrivate || isOwnerHidden(ctx, repo)
}

// TokenIsPublicOnly reports whether the request is authenticated by a public-only API token. A
// non-token request, or a token with no recorded scope, is not public-only.
func TokenIsPublicOnly(ctx *Context) bool {
	scope, hasApiTokenScope := ctx.Data["ApiTokenScope"].(auth_model.AccessTokenScope)
	if !hasApiTokenScope {
		return false
	}
	publicOnly, _ := scope.PublicOnly()
	return publicOnly
}

// CheckTokenScopes checks whether the authenticated API token contains any of the given scopes.
func CheckTokenScopes(ctx *Context, repo *repo_model.Repository, scopes ...auth_model.AccessTokenScope) {
	scope, hasApiTokenScope := ctx.Data["ApiTokenScope"].(auth_model.AccessTokenScope)
	if !hasApiTokenScope {
		return
	}

	required := make([]string, 0, len(scopes))
	for _, s := range scopes {
		required = append(required, string(s))
	}
	attrs := append(actorAttrs(ctx.Doer),
		attribute.String("token_scope", string(scope)),
		attribute.StringSlice("token_scopes_required", required),
	)
	if repo != nil {
		attrs = append(attrs, attribute.Int64("repo_id", repo.ID), attribute.Bool("repo_is_private", repo.IsPrivate))
		if repo.LoadOwner(ctx) == nil && repo.Owner != nil {
			attrs = append(attrs, attribute.String("owner_visibility", repo.Owner.Visibility.String()))
		}
	}
	_, span := tracer.Start(ctx, "token_scope_check", trace.WithAttributes(attrs...))
	outcome := "allowed"
	defer func() { endSpanByStatus(span, ctx.Base, outcome) }()

	publicOnly, err := scope.PublicOnly()
	if err != nil {
		span.RecordError(err)
		ctx.ServerError("PublicOnly", err)
		return
	}
	span.SetAttributes(attribute.Bool("token_public_only", publicOnly))

	if publicOnly && publicOnlyTokenDeniedRepo(ctx, repo) {
		outcome = "refused_public_only"
		ctx.HTTPError(http.StatusForbidden)
		return
	}

	scopeMatched, err := scope.HasAnyScope(scopes...)
	if err != nil {
		span.RecordError(err)
		ctx.ServerError("HasAnyScope", err)
		return
	}

	if !scopeMatched {
		outcome = "refused_scope"
		ctx.HTTPError(http.StatusForbidden)
	}
}

// startRepoUnitCheck opens the span of a repository permission middleware with the permission values it compares.
func startRepoUnitCheck(ctx *Context, kind string, unitTypes ...unit.Type) trace.Span {
	attrs := append(actorAttrs(ctx.Doer),
		attribute.String("check_kind", kind),
		attribute.Int64("units_required", int64(len(unitTypes))),
		attribute.Int64("repo_access_mode", int64(ctx.Repo.Permission.AccessMode)),
		attribute.Bool("doer_needs_2fa", ctx.Session != nil && ctx.DoerNeedTwoFactorAuth()),
	)
	if repo := ctx.Repo.Repository; repo != nil {
		enabled := 0
		for _, t := range unitTypes {
			if repo.UnitEnabled(ctx, t) {
				enabled++
			}
		}
		attrs = append(attrs,
			attribute.Int64("repo_id", repo.ID),
			attribute.Int64("owner_id", repo.OwnerID),
			attribute.Bool("repo_is_archived", repo.IsArchived),
			attribute.Int64("units_enabled", int64(enabled)),
		)
	}
	_, span := tracer.Start(ctx, "repo_unit_check", trace.WithAttributes(attrs...))
	return span
}

// RequireRepoAdmin returns a middleware for requiring repository admin permission
func RequireRepoAdmin() func(ctx *Context) {
	return func(ctx *Context) {
		span := startRepoUnitCheck(ctx, "repo_admin")
		if !ctx.IsSigned || !ctx.Repo.Permission.IsAdmin() {
			endSpanByStatus(span, ctx.Base, "refused")
			ctx.NotFound(nil)
			return
		}
		endSpanByStatus(span, ctx.Base, "allowed")
	}
}

// CanWriteToBranch checks if the user is allowed to write to the branch of the repo
func CanWriteToBranch() func(ctx *Context) {
	return func(ctx *Context) {
		span := startRepoUnitCheck(ctx, "branch_writer", unit.TypeCode)
		if !ctx.Repo.CanWriteToBranch(ctx, ctx.Doer, ctx.Repo.BranchName) {
			endSpanByStatus(span, ctx.Base, "refused")
			ctx.NotFound(nil)
			return
		}
		endSpanByStatus(span, ctx.Base, "allowed")
	}
}

// RequireUnitWriter returns a middleware for requiring repository write to one of the unit permission
func RequireUnitWriter(unitTypes ...unit.Type) func(ctx *Context) {
	return func(ctx *Context) {
		span := startRepoUnitCheck(ctx, "unit_writer", unitTypes...)
		if slices.ContainsFunc(unitTypes, ctx.Repo.Permission.CanWrite) {
			endSpanByStatus(span, ctx.Base, "allowed")
			return
		}
		endSpanByStatus(span, ctx.Base, "refused")
		ctx.NotFound(nil)
	}
}

// RequireUnitReader returns a middleware for requiring repository write to one of the unit permission
func RequireUnitReader(unitTypes ...unit.Type) func(ctx *Context) {
	return func(ctx *Context) {
		span := startRepoUnitCheck(ctx, "unit_reader", unitTypes...)
		for _, unitType := range unitTypes {
			if ctx.Repo.Permission.CanRead(unitType) {
				endSpanByStatus(span, ctx.Base, "allowed")
				return
			}
			if unitType == unit.TypeCode && canWriteAsMaintainer(ctx) {
				endSpanByStatus(span, ctx.Base, "allowed_as_maintainer")
				return
			}
		}
		endSpanByStatus(span, ctx.Base, "refused")
		ctx.NotFound(nil)
	}
}

// CheckRepoScopedToken checks whether the authenticated API token has repo scope.
func CheckRepoScopedToken(ctx *Context, repo *repo_model.Repository, level auth_model.AccessTokenScopeLevel) {
	CheckTokenScopes(ctx, repo, auth_model.GetRequiredScopes(level, auth_model.AccessTokenScopeCategoryRepository)...)
}
