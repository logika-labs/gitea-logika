// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package v1

import (
	auth_model "gitea.dev/models/auth"
	"gitea.dev/models/perm"
	"gitea.dev/models/unit"
	user_model "gitea.dev/models/user"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
)

func allowedOr(refused bool, outcome string) string {
	if refused {
		return outcome
	}
	return "allowed"
}

// logRepoAccess logs a repo-scoped middleware's decision beside the access modes it compared.
func logRepoAccess(ctx *context.APIContext, check, outcome string, unitTypes []unit.Type, required perm.AccessMode, extra ...attribute.KeyValue) {
	attrs := append(extra,
		attribute.String("access_check", check),
		attribute.Bool("actor_is_admin", ctx.IsUserSiteAdmin()),
	)
	if ctx.Repo != nil && ctx.Repo.Repository != nil {
		unitMode := perm.AccessModeNone
		for _, t := range unitTypes {
			unitMode = max(unitMode, ctx.Repo.Permission.UnitAccessMode(t))
		}
		attrs = append(attrs,
			attribute.Int64("repo_id", ctx.Repo.Repository.ID),
			attribute.Int64("repo_access_mode", int64(ctx.Repo.Permission.AccessMode)),
			attribute.Int64("unit_access_mode", int64(unitMode)),
			attribute.Bool("repo_is_archived", ctx.Repo.Repository.IsArchived),
			attribute.Bool("repo_is_mirror", ctx.Repo.Repository.IsMirror),
			attribute.Bool("repo_is_empty", ctx.Repo.Repository.IsEmpty),
		)
	}
	if required != perm.AccessModeNone {
		attrs = append(attrs, attribute.Int64("access_mode_required", int64(required)))
	}
	utils.LogAPIDecision(ctx, "api_repo_access_check", outcome, attrs...)
}

func userVisibility(u *user_model.User) string {
	if u == nil {
		return ""
	}
	return u.Visibility.String()
}

// logUserAccess logs an actor-scoped middleware's decision beside who the actor is.
func logUserAccess(ctx *context.APIContext, check, outcome string, attrs ...attribute.KeyValue) {
	attrs = append(attrs,
		attribute.String("access_check", check),
		attribute.Bool("is_signed_in", ctx.IsSigned),
		attribute.Bool("actor_is_admin", ctx.IsUserSiteAdmin()))
	utils.LogAPIDecision(ctx, "api_user_access_check", outcome, attrs...)
}

// logFeature logs a refusal or pass decided by whether the site enables a feature.
func logFeature(ctx *context.APIContext, feature string, enabled bool) {
	utils.LogAPIDecision(ctx, "api_feature_check", allowedOr(!enabled, "refused_disabled"),
		attribute.String("feature", feature), attribute.Bool("feature_enabled", enabled))
}

// logOrgAccess logs an organization or team middleware's decision beside the relations it read.
func logOrgAccess(ctx *context.APIContext, check, outcome string, orgID int64, attrs ...attribute.KeyValue) {
	attrs = append(attrs,
		attribute.String("access_check", check),
		attribute.Bool("is_signed_in", ctx.IsSigned),
		attribute.Bool("actor_is_admin", ctx.IsUserSiteAdmin()))
	if orgID != 0 {
		attrs = append(attrs, attribute.Int64("org_id", orgID))
	}
	utils.LogAPIDecision(ctx, "api_org_access_check", outcome, attrs...)
}

func scopeCategoryName(c auth_model.AccessTokenScopeCategory) string {
	switch c {
	case auth_model.AccessTokenScopeCategoryActivityPub:
		return "activitypub"
	case auth_model.AccessTokenScopeCategoryAdmin:
		return "admin"
	case auth_model.AccessTokenScopeCategoryMisc:
		return "misc"
	case auth_model.AccessTokenScopeCategoryNotification:
		return "notification"
	case auth_model.AccessTokenScopeCategoryOrganization:
		return "organization"
	case auth_model.AccessTokenScopeCategoryPackage:
		return "package"
	case auth_model.AccessTokenScopeCategoryIssue:
		return "issue"
	case auth_model.AccessTokenScopeCategoryRepository:
		return "repository"
	case auth_model.AccessTokenScopeCategoryUser:
		return "user"
	}
	return "unknown"
}
