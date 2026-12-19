// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package web

import (
	"gitea.dev/models/perm"
	"gitea.dev/models/unit"
	"gitea.dev/modules/structs"
	"gitea.dev/routers/web/webop"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
)

// featureGate answers status when the site disables the feature a route depends on, logging the setting it read.
func featureGate(ctx *context.Context, feature string, enabled bool, status int) {
	op := webop.StartWebOp(ctx, "web_feature_check",
		attribute.String("feature", feature),
		attribute.Bool("feature_enabled", enabled),
	)
	defer op.End()
	if !enabled {
		op.Outcome("refused_disabled")
		ctx.HTTPError(status)
		return
	}
	op.Outcome("allowed")
}

// startOwnerAccessCheck opens web_owner_access_check for a check on the user or organization a route is about.
func startOwnerAccessCheck(ctx *context.Context, check string, attrs ...attribute.KeyValue) *webop.Op {
	attrs = append(attrs,
		attribute.String("owner_access_check", check),
		attribute.Int64("owner_id", ctx.ContextUser.ID),
		attribute.Bool("owner_is_org", ctx.ContextUser.IsOrganization()),
		attribute.String("owner_visibility", ctx.ContextUser.Visibility.String()),
		attribute.Bool("is_signed_in", ctx.Doer != nil),
	)
	if ctx.Doer != nil {
		attrs = append(attrs, attribute.Int64("actor_id", ctx.Doer.ID), attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin))
	}
	return webop.StartWebOp(ctx, "web_owner_access_check", attrs...)
}

// checkAnyRepoUnitAccess refuses an organization route unless the actor's teams give accessMode on unitType in some repository.
func checkAnyRepoUnitAccess(ctx *context.Context, unitType unit.Type, accessMode perm.AccessMode, ignoreGlobal bool) {
	op := startOwnerAccessCheck(ctx, "any_repo_unit",
		attribute.String("unit_type", unitType.LogString()),
		attribute.Int64("access_mode_required", int64(accessMode)),
		attribute.Bool("unit_globally_disabled", unitType.UnitGlobalDisabled()),
		attribute.Bool("unit_global_ignored", ignoreGlobal),
	)
	defer op.End()
	// only check global disabled units when ignoreGlobal is false
	if !ignoreGlobal && unitType.UnitGlobalDisabled() {
		op.Outcome("refused_unit_disabled")
		ctx.NotFound(nil)
		return
	}
	if ctx.ContextUser.IsOrganization() {
		granted := ctx.Org.Organization.AnyRepoUnitPermission(ctx, ctx.Doer, unitType)
		op.SetWebAttrs(attribute.Int64("owner_unit_access_mode", int64(granted)))
		if granted < accessMode {
			op.Outcome("refused_insufficient_access")
			ctx.NotFound(nil)
			return
		}
	}
	op.Outcome("allowed")
}

func checkPackageAccess(ctx *context.Context, accessMode perm.AccessMode) {
	op := startOwnerAccessCheck(ctx, "package",
		attribute.Int64("access_mode_required", int64(accessMode)),
		attribute.Int64("actor_package_access_mode", int64(ctx.Package.AccessMode)),
	)
	defer op.End()
	if ctx.Package.AccessMode < accessMode && !ctx.IsUserSiteAdmin() {
		op.Outcome("refused_insufficient_access")
		ctx.NotFound(nil)
		return
	}
	op.Outcome("allowed")
}

// checkIndividualVisibility applies an individual owner's visibility; organizations are checked by OrgAssignment.
func checkIndividualVisibility(ctx *context.Context) {
	op := startOwnerAccessCheck(ctx, "individual_visibility")
	defer op.End()
	op.Outcome("allowed")
	if ctx.ContextUser.IsIndividual() {
		switch ctx.ContextUser.Visibility {
		case structs.VisibleTypePrivate:
			if ctx.Doer == nil || (ctx.ContextUser.ID != ctx.Doer.ID && !ctx.Doer.IsAdmin) {
				op.Outcome("refused_not_visible")
				ctx.NotFound(nil)
				return
			}
		case structs.VisibleTypeLimited:
			if ctx.Doer == nil {
				op.Outcome("refused_not_visible")
				ctx.NotFound(nil)
				return
			}
		}
	}
}

// checkIndividualProjectsOwner lets only the owner write an individual's projects.
func checkIndividualProjectsOwner(ctx *context.Context) {
	op := startOwnerAccessCheck(ctx, "individual_projects_owner")
	defer op.End()
	if ctx.ContextUser.IsIndividual() && ctx.ContextUser.ID != ctx.Doer.ID {
		op.Outcome("refused_not_owner")
		ctx.NotFound(nil)
		return
	}
	op.Outcome("allowed")
}
