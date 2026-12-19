// Copyright 2025 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package setting

import (
	"errors"
	"net/http"

	"gitea.dev/models/actions"
	repo_model "gitea.dev/models/repo"
	unit_model "gitea.dev/models/unit"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/templates"
	"gitea.dev/modules/util"
	"gitea.dev/routers/web/repo/repotrace"
	shared_actions "gitea.dev/routers/web/shared/actions"
	"gitea.dev/services/context"
	repo_service "gitea.dev/services/repository"

	"go.opentelemetry.io/otel/attribute"
)

const tplRepoActionsGeneralSettings templates.TplName = "repo/settings/actions"

func ActionsGeneralSettings(ctx *context.Context) {
	span := repotrace.StartPageView(ctx, "settings_actions")
	defer span.End()

	ctx.Data["Title"] = ctx.Tr("actions.general")
	ctx.Data["PageType"] = "general"
	ctx.Data["PageIsActionsSettingsGeneral"] = true

	actionsUnit, err := ctx.Repo.Repository.GetUnit(ctx, unit_model.TypeActions)
	if err != nil && !repo_model.IsErrUnitTypeNotExist(err) {
		ctx.ServerError("GetUnit", err)
		return
	}
	if actionsUnit == nil { // no actions unit
		ctx.HTML(http.StatusOK, tplRepoActionsGeneralSettings)
		return
	}

	actionsCfg := actionsUnit.ActionsConfig()

	// Token permission settings
	ctx.Data["TokenPermissionModePermissive"] = repo_model.ActionsTokenPermissionModePermissive
	ctx.Data["TokenPermissionModeRestricted"] = repo_model.ActionsTokenPermissionModeRestricted

	// Follow owner config (only for repos in orgs)
	ctx.Data["OverrideOwnerConfig"] = actionsCfg.OverrideOwnerConfig
	if actionsCfg.OverrideOwnerConfig {
		ctx.Data["MaxTokenPermissions"] = actionsCfg.GetMaxTokenPermissions()
		ctx.Data["TokenPermissionMode"] = actionsCfg.TokenPermissionMode
		ctx.Data["EnableMaxTokenPermissions"] = actionsCfg.MaxTokenPermissions != nil
	} else {
		ownerActionsConfig, err := actions.GetOwnerActionsConfig(ctx, ctx.Repo.Repository.OwnerID)
		if err != nil {
			ctx.ServerError("GetOwnerActionsConfig", err)
			return
		}
		ctx.Data["MaxTokenPermissions"] = ownerActionsConfig.GetMaxTokenPermissions()
		ctx.Data["TokenPermissionMode"] = ownerActionsConfig.TokenPermissionMode
		ctx.Data["EnableMaxTokenPermissions"] = ownerActionsConfig.MaxTokenPermissions != nil
	}

	if ctx.Repo.Repository.IsPrivate {
		collaborativeOwnerIDs := actionsCfg.CollaborativeOwnerIDs
		collaborativeOwners, err := user_model.GetUsersByIDs(ctx, collaborativeOwnerIDs)
		if err != nil {
			ctx.ServerError("GetUsersByIDs", err)
			return
		}
		ctx.Data["CollaborativeOwners"] = collaborativeOwners
	}

	ctx.HTML(http.StatusOK, tplRepoActionsGeneralSettings)
}

func ActionsUnitPost(ctx *context.Context) {
	span := repotrace.StartSettingWrite(ctx, "actions_unit")
	defer span.End()

	redirectURL := ctx.Repo.RepoLink + "/settings/actions/general"
	enableActionsUnit := ctx.FormBool("enable_actions")
	repo := ctx.Repo.Repository
	span.Span.SetAttributes(
		attribute.Bool("actions_unit_enabled_requested", enableActionsUnit),
		attribute.Bool("actions_unit_globally_disabled", unit_model.TypeActions.UnitGlobalDisabled()),
	)

	var err error
	if enableActionsUnit && !unit_model.TypeActions.UnitGlobalDisabled() {
		err = repo_service.UpdateRepositoryUnits(ctx, repo, []repo_model.RepoUnit{newRepoUnit(repo, unit_model.TypeActions, nil)}, nil)
	} else if !unit_model.TypeActions.UnitGlobalDisabled() {
		err = repo_service.UpdateRepositoryUnits(ctx, repo, nil, []unit_model.Type{unit_model.TypeActions})
	}

	if err != nil {
		ctx.ServerError("UpdateRepositoryUnits", err)
		return
	}
	if stored, err := repo_model.GetRepositoryByID(ctx, repo.ID); err != nil {
		span.Fail(err)
	} else {
		_, errUnit := stored.GetUnit(ctx, unit_model.TypeActions)
		span.Span.SetAttributes(attribute.Bool("actions_unit_enabled_after", errUnit == nil))
	}

	ctx.Flash.Success(ctx.Tr("repo.settings.update_settings_success"))
	ctx.Redirect(redirectURL)
}

func AddCollaborativeOwner(ctx *context.Context) {
	span := repotrace.StartSettingWrite(ctx, "actions_collaborative_owner_add")
	defer span.End()

	collUser, err := user_model.GetUserByName(ctx, ctx.FormString("collaborative_owner"))
	if err != nil {
		if errors.Is(err, util.ErrNotExist) {
			span.Refuse("user_not_found")
			ctx.JSONError(ctx.Tr("form.user_not_exist"))
		} else {
			ctx.ServerError("GetUserByName", err)
		}
		return
	}

	actionsUnit, err := ctx.Repo.Repository.GetUnit(ctx, unit_model.TypeActions)
	if err != nil {
		ctx.ServerError("GetUnit", err)
		return
	}
	actionsCfg := actionsUnit.ActionsConfig()
	span.Span.SetAttributes(attribute.Int64("collaborative_owner_id", collUser.ID))
	actionsCfg.AddCollaborativeOwner(collUser.ID)
	if err := repo_model.UpdateRepoUnitConfig(ctx, actionsUnit); err != nil {
		ctx.ServerError("UpdateRepoUnitConfig", err)
		return
	}
	logCollaborativeOwnerStored(ctx, span, collUser.ID)

	ctx.JSONOK()
}

func DeleteCollaborativeOwner(ctx *context.Context) {
	span := repotrace.StartSettingWrite(ctx, "actions_collaborative_owner_delete")
	defer span.End()

	ownerID := ctx.FormInt64("id")
	span.Span.SetAttributes(attribute.Int64("collaborative_owner_id", ownerID))
	actionsUnit, err := ctx.Repo.Repository.GetUnit(ctx, unit_model.TypeActions)
	if err != nil {
		ctx.ServerError("GetUnit", err)
		return
	}
	actionsCfg := actionsUnit.ActionsConfig()
	if !actionsCfg.IsCollaborativeOwner(ownerID) {
		span.Refuse("not_collaborative_owner", attribute.Bool("collaborative_owner_listed_before", false))
		ctx.Flash.Error(ctx.Tr("actions.general.collaborative_owner_not_exist"))
		ctx.JSONErrorNotFound()
		return
	}
	span.Span.SetAttributes(attribute.Bool("collaborative_owner_listed_before", true))
	actionsCfg.RemoveCollaborativeOwner(ownerID)
	if err := repo_model.UpdateRepoUnitConfig(ctx, actionsUnit); err != nil {
		ctx.ServerError("UpdateRepoUnitConfig", err)
		return
	}
	logCollaborativeOwnerStored(ctx, span, ownerID)

	ctx.JSONOK()
}

// UpdateTokenPermissions updates the token permission settings for the repository
func UpdateTokenPermissions(ctx *context.Context) {
	span := repotrace.StartSettingWrite(ctx, "actions_token_permissions")
	defer span.End()

	redirectURL := ctx.Repo.RepoLink + "/settings/actions/general"

	actionsUnit, err := ctx.Repo.Repository.GetUnit(ctx, unit_model.TypeActions)
	if err != nil {
		ctx.ServerError("GetUnit", err)
		return
	}

	actionsCfg := actionsUnit.ActionsConfig()

	// Update Override Owner Config (for repos in orgs)
	// If checked, it means we WANT to override (opt-out of following)
	actionsCfg.OverrideOwnerConfig = ctx.FormBool("override_owner_config")
	span.Span.SetAttributes(
		attribute.Bool("override_owner_config_requested", actionsCfg.OverrideOwnerConfig),
		attribute.String("token_permission_mode_requested", ctx.FormString("token_permission_mode")),
	)

	// Update permission mode (only if overriding owner config)
	shouldUpdate := actionsCfg.OverrideOwnerConfig

	if shouldUpdate {
		permissionMode, permissionModeValid := util.EnumValue(repo_model.ActionsTokenPermissionMode(ctx.FormString("token_permission_mode")))
		if !permissionModeValid {
			span.Refuse("invalid_permission_mode")
			ctx.Flash.Error("Invalid token permission mode")
			ctx.Redirect(redirectURL)
			return
		}
		actionsCfg.TokenPermissionMode = permissionMode
	}

	// Update Maximum Permissions (radio buttons: none/read/write)
	enableMaxPermissions := ctx.FormBool("enable_max_permissions")
	if shouldUpdate {
		if enableMaxPermissions {
			actionsCfg.MaxTokenPermissions = shared_actions.ParseMaxTokenPermissions(ctx)
		} else {
			// If not enabled, ensure any sent permissions are ignored and set to nil
			actionsCfg.MaxTokenPermissions = nil
		}
	}

	if err := repo_model.UpdateRepoUnitConfig(ctx, actionsUnit); err != nil {
		ctx.ServerError("UpdateRepoUnitConfig", err)
		return
	}
	if stored, err := actionsUnitConfig(ctx); err != nil {
		span.Fail(err)
	} else {
		span.Span.SetAttributes(
			attribute.Bool("override_owner_config_after", stored.OverrideOwnerConfig),
			attribute.String("token_permission_mode_after", string(stored.TokenPermissionMode)),
		)
	}

	ctx.Flash.Success(ctx.Tr("repo.settings.update_settings_success"))
	ctx.Redirect(redirectURL)
}
