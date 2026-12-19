// Copyright 2014 The Gogs Authors. All rights reserved.
// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package org

import (
	"errors"
	"net/http"
	"net/url"

	"gitea.dev/models/db"
	packages_model "gitea.dev/models/packages"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/models/webhook"
	"gitea.dev/modules/log"
	"gitea.dev/modules/optional"
	repo_module "gitea.dev/modules/repository"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/structs"
	"gitea.dev/modules/templates"
	"gitea.dev/modules/util"
	"gitea.dev/modules/web"
	shared_user "gitea.dev/routers/web/shared/user"
	user_setting "gitea.dev/routers/web/user/setting"
	"gitea.dev/routers/web/webop"
	"gitea.dev/services/audit"
	"gitea.dev/services/context"
	"gitea.dev/services/forms"
	org_service "gitea.dev/services/org"
	user_service "gitea.dev/services/user"

	"go.opentelemetry.io/otel/attribute"
)

const (
	// tplSettingsOptions template path for render settings
	tplSettingsOptions templates.TplName = "org/settings/options"
	// tplSettingsHooks template path for render hook settings
	tplSettingsHooks templates.TplName = "org/settings/hooks"
	// tplSettingsLabels template path for render labels settings
	tplSettingsLabels templates.TplName = "org/settings/labels"
)

// Settings render the main settings page
func Settings(ctx *context.Context) {
	ctx.Data["Title"] = ctx.Tr("org.settings")
	ctx.Data["PageIsOrgSettings"] = true
	ctx.Data["PageIsSettingsOptions"] = true
	ctx.Data["CurrentVisibility"] = ctx.Org.Organization.Visibility
	ctx.Data["RepoAdminChangeTeamAccess"] = ctx.Org.Organization.RepoAdminChangeTeamAccess
	ctx.Data["ContextUser"] = ctx.ContextUser

	if _, err := shared_user.RenderUserOrgHeader(ctx); err != nil {
		ctx.ServerError("RenderUserOrgHeader", err)
		return
	}

	ctx.HTML(http.StatusOK, tplSettingsOptions)
}

// SettingsPost response for settings change submitted
func SettingsPost(ctx *context.Context) {
	form := web.GetForm[*forms.UpdateOrgSettingForm](ctx)
	ctx.Data["Title"] = ctx.Tr("org.settings")
	ctx.Data["PageIsOrgSettings"] = true
	ctx.Data["PageIsSettingsOptions"] = true
	ctx.Data["CurrentVisibility"] = ctx.Org.Organization.Visibility
	op := startOrgWrite(ctx, "settings_update",
		attribute.Int64("org_max_repo_creation_before", int64(ctx.Org.Organization.MaxRepoCreation)),
		attribute.Bool("org_repo_admin_change_team_access_before", ctx.Org.Organization.RepoAdminChangeTeamAccess),
	)
	defer op.End()
	if form.MaxRepoCreation != nil {
		op.SetWebAttrs(attribute.Int64("org_max_repo_creation_requested", int64(*form.MaxRepoCreation)))
	}
	if form.RepoAdminChangeTeamAccess != nil {
		op.SetWebAttrs(attribute.Bool("org_repo_admin_change_team_access_requested", *form.RepoAdminChangeTeamAccess))
	}

	if ctx.HasError() {
		op.Outcome("refused_form_invalid")
		ctx.HTML(http.StatusOK, tplSettingsOptions)
		return
	}

	org := ctx.Org.Organization
	if err := org_service.UpdateOrgEmailAddress(ctx, org, form.Email); err != nil {
		if errors.Is(err, util.ErrInvalidArgument) {
			op.Outcome("refused_email_invalid")
			ctx.Data["Err_Email"] = true
			ctx.RenderWithErrDeprecated(ctx.Tr("form.email_invalid"), tplSettingsOptions, &form)
			return
		}
		op.Fail(err)
		ctx.ServerError("UpdateOrgEmailAddress", err)
		return
	}

	opts := &user_service.UpdateOptions{
		FullName:                  optional.FromPtr(form.FullName),
		Description:               optional.FromPtr(form.Description),
		Website:                   optional.FromPtr(form.Website),
		Location:                  optional.FromPtr(form.Location),
		RepoAdminChangeTeamAccess: optional.FromPtr(form.RepoAdminChangeTeamAccess),
	}
	if ctx.Doer.IsAdmin {
		opts.MaxRepoCreation = optional.FromPtr(form.MaxRepoCreation)
	}

	if err := user_service.UpdateUser(ctx, org.AsUser(), opts); err != nil {
		op.Fail(err)
		ctx.ServerError("UpdateUser", err)
		return
	}
	if stored, err := user_model.GetUserByID(ctx, org.ID); err != nil {
		op.Error(err)
	} else {
		op.SetWebAttrs(attribute.Int64("org_max_repo_creation_after", int64(stored.MaxRepoCreation)),
			attribute.Bool("org_repo_admin_change_team_access_after", stored.RepoAdminChangeTeamAccess))
	}
	op.Outcome("done")

	log.Trace("Organization setting updated: %s", org.Name)
	ctx.Flash.Success(ctx.Tr("org.settings.update_setting_success"))
	ctx.Redirect(ctx.Org.OrgLink + "/settings")
}

// SettingsAvatar response for change avatar on settings page
func SettingsAvatar(ctx *context.Context) {
	form := web.GetForm[*forms.AvatarForm](ctx)
	form.Source = forms.AvatarLocal
	op := webop.StartAvatarOp(ctx, "org", "update", ctx.Org.Organization.ID)
	defer op.End()
	err := user_setting.UpdateAvatarSetting(ctx, form, ctx.Org.Organization.AsUser())
	webop.EndAvatarOp(ctx, op, ctx.Org.Organization.ID, err, true)
	if err != nil {
		ctx.Flash.Error(err.Error())
	} else {
		ctx.Flash.Success(ctx.Tr("org.settings.update_avatar_success"))
	}

	ctx.Redirect(ctx.Org.OrgLink + "/settings")
}

// SettingsDeleteAvatar response for delete avatar on settings page
func SettingsDeleteAvatar(ctx *context.Context) {
	op := webop.StartAvatarOp(ctx, "org", "delete", ctx.Org.Organization.ID)
	defer op.End()
	err := user_service.DeleteAvatar(ctx, ctx.Org.Organization.AsUser())
	webop.EndAvatarOp(ctx, op, ctx.Org.Organization.ID, err, false)
	if err != nil {
		ctx.Flash.Error(err.Error())
	}

	ctx.JSONRedirect(ctx.Org.OrgLink + "/settings")
}

// SettingsDeleteOrgPost response for deleting an organization
func SettingsDeleteOrgPost(ctx *context.Context) {
	op := webop.StartWebOp(ctx, "web_org_write",
		attribute.String("org_action", "delete"),
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin),
		attribute.Bool("actor_is_org_owner", ctx.Org.IsOwner),
		attribute.Int64("org_id", ctx.Org.Organization.ID),
	)
	defer op.End()
	if ctx.Org.Organization.Name != ctx.FormString("org_name") {
		op.Outcome("refused_confirmation_mismatch")
		ctx.JSONError(ctx.Tr("form.enterred_invalid_org_name"))
		return
	}

	if err := org_service.DeleteOrganization(ctx, ctx.Org.Organization, false /* no purge */); err != nil {
		if repo_model.IsErrUserOwnRepos(err) {
			op.Outcome("refused_owns_repos")
			ctx.JSONError(ctx.Tr("form.org_still_own_repo"))
		} else if packages_model.IsErrUserOwnPackages(err) {
			op.Outcome("refused_owns_packages")
			ctx.JSONError(ctx.Tr("form.org_still_own_packages"))
		} else {
			op.Fail(err)
			log.Error("DeleteOrganization: %v", err)
			ctx.JSONError(util.Iif(ctx.Doer.IsAdmin, err.Error(), string(ctx.Tr("org.settings.delete_failed"))))
		}
		return
	}

	_, errAfter := user_model.GetUserByID(ctx, ctx.Org.Organization.ID)
	op.SetWebAttrs(attribute.Bool("org_exists_after", !user_model.IsErrUserNotExist(errAfter)))
	op.Outcome("done")
	ctx.Flash.Success(ctx.Tr("org.settings.delete_successful", ctx.Org.Organization.Name))
	ctx.JSONRedirect(setting.AppSubURL + "/")
}

// Webhooks render webhook list page
func Webhooks(ctx *context.Context) {
	ctx.Data["Title"] = ctx.Tr("org.settings")
	ctx.Data["PageIsOrgSettings"] = true
	ctx.Data["PageIsSettingsHooks"] = true
	ctx.Data["BaseLink"] = ctx.Org.OrgLink + "/settings/hooks"
	ctx.Data["BaseLinkNew"] = ctx.Org.OrgLink + "/settings/hooks"
	ctx.Data["Description"] = ctx.Tr("org.settings.hooks_desc")

	ws, err := db.Find[webhook.Webhook](ctx, webhook.ListWebhookOptions{OwnerID: ctx.Org.Organization.ID})
	if err != nil {
		ctx.ServerError("ListWebhooksByOpts", err)
		return
	}

	if _, err := shared_user.RenderUserOrgHeader(ctx); err != nil {
		ctx.ServerError("RenderUserOrgHeader", err)
		return
	}

	ctx.Data["Webhooks"] = ws
	ctx.HTML(http.StatusOK, tplSettingsHooks)
}

// DeleteWebhook response for delete webhook
func DeleteWebhook(ctx *context.Context) {
	hookID := ctx.FormInt64("id")
	op := startOrgWrite(ctx, "webhook_delete", attribute.Int64("webhook_id", hookID))
	defer op.End()
	logWebhookOwner(ctx, op, hookID, true)
	hook, err := webhook.GetWebhookByOwnerID(ctx, ctx.Org.Organization.ID, hookID)
	if err != nil {
		if webhook.IsErrWebhookNotExist(err) {
			op.Outcome("refused_not_found")
		} else {
			op.Fail(err)
		}
		ctx.Flash.Error("GetWebhookByOwnerID: " + err.Error())
	} else if err := webhook.DeleteWebhookByOwnerID(ctx, ctx.Org.Organization.ID, hook.ID); err != nil {
		op.Fail(err)
		ctx.Flash.Error("DeleteWebhookByOwnerID: " + err.Error())
	} else {
		logWebhookOwner(ctx, op, hookID, false)
		op.Outcome("done")
		audit.RecordScoped(ctx, ctx.Org.Organization.AsUser(), nil, audit.WebhookRemove, "webhook", hook.URL)

		ctx.Flash.Success(ctx.Tr("repo.settings.webhook_deletion_success"))
	}

	ctx.JSONRedirect(ctx.Org.OrgLink + "/settings/hooks")
}

// Labels render organization labels page
func Labels(ctx *context.Context) {
	ctx.Data["Title"] = ctx.Tr("repo.labels")
	ctx.Data["PageIsOrgSettings"] = true
	ctx.Data["PageIsOrgSettingsLabels"] = true
	ctx.Data["LabelTemplateFiles"] = repo_module.LabelTemplateFiles

	if _, err := shared_user.RenderUserOrgHeader(ctx); err != nil {
		ctx.ServerError("RenderUserOrgHeader", err)
		return
	}

	ctx.HTML(http.StatusOK, tplSettingsLabels)
}

// SettingsRenamePost response for renaming organization
func SettingsRenamePost(ctx *context.Context) {
	op := webop.StartWebOp(ctx, "web_org_write",
		attribute.String("org_action", "rename"),
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin),
		attribute.Bool("actor_is_org_owner", ctx.Org.IsOwner),
		attribute.Int64("org_id", ctx.Org.Organization.ID),
	)
	defer op.End()
	form := web.GetForm[*forms.RenameOrgForm](ctx)
	if ctx.HasError() {
		op.Outcome("refused_form_invalid")
		ctx.JSONError(ctx.GetErrMsg())
		return
	}

	oldOrgName, newOrgName := ctx.Org.Organization.Name, form.NewOrgName
	op.SetWebAttrs(attribute.String("org_name_before", oldOrgName), attribute.String("org_new_name_requested", newOrgName), attribute.String("org_name_confirmed", form.OrgName))

	if form.OrgName != oldOrgName {
		op.Outcome("refused_confirmation_mismatch")
		ctx.JSONError(ctx.Tr("form.enterred_invalid_org_name"))
		return
	}
	if newOrgName == oldOrgName {
		op.Outcome("skipped_no_change")
		ctx.JSONError(ctx.Tr("org.settings.rename_no_change"))
		return
	}

	if err := user_service.RenameUser(ctx, ctx.Org.Organization.AsUser(), newOrgName, ctx.Doer); err != nil {
		if user_model.IsErrUserAlreadyExist(err) {
			op.Outcome("refused_name_taken")
			ctx.JSONError(ctx.Tr("org.form.name_been_taken", newOrgName))
		} else if db.IsErrNameReserved(err) {
			op.Outcome("refused_name_reserved")
			ctx.JSONError(ctx.Tr("org.form.name_reserved", newOrgName))
		} else if db.IsErrNamePatternNotAllowed(err) {
			op.Outcome("refused_name_pattern")
			ctx.JSONError(ctx.Tr("org.form.name_pattern_not_allowed", newOrgName))
		} else {
			op.Fail(err)
			log.Error("RenameOrganization: %v", err)
			ctx.JSONError(util.Iif(ctx.Doer.IsAdmin, err.Error(), string(ctx.Tr("org.settings.rename_failed"))))
		}
		return
	}

	if stored, err := user_model.GetUserByID(ctx, ctx.Org.Organization.ID); err != nil {
		op.Error(err)
	} else {
		op.SetWebAttrs(attribute.String("org_name_after", stored.Name))
	}
	op.Outcome("done")
	ctx.Flash.Success(ctx.Tr("org.settings.rename_success", oldOrgName, newOrgName))
	ctx.JSONRedirect(setting.AppSubURL + "/org/" + url.PathEscape(newOrgName) + "/settings")
}

// SettingsChangeVisibilityPost response for change organization visibility
func SettingsChangeVisibilityPost(ctx *context.Context) {
	op := webop.StartWebOp(ctx, "web_org_write",
		attribute.String("org_action", "change_visibility"),
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin),
		attribute.Bool("actor_is_org_owner", ctx.Org.IsOwner),
		attribute.Int64("org_id", ctx.Org.Organization.ID),
	)
	defer op.End()
	visibilityStr := ctx.FormString("visibility")
	visibility, ok := structs.VisibilityModes[structs.VisibilityString(visibilityStr)]
	op.SetWebAttrs(attribute.String("org_visibility_requested", visibilityStr), attribute.String("org_visibility_before", ctx.Org.Organization.Visibility.String()))
	if !ok {
		op.Outcome("refused_form_invalid")
		ctx.Flash.Error(ctx.Tr("invalid_data", visibilityStr))
		ctx.JSONRedirect(setting.AppSubURL + "/org/" + url.PathEscape(ctx.Org.Organization.Name) + "/settings")
		return
	}

	if ctx.Org.Organization.Visibility == visibility {
		op.Outcome("skipped_no_change")
		ctx.Flash.Info(ctx.Tr("nothing_has_been_changed"))
		ctx.JSONRedirect(setting.AppSubURL + "/org/" + url.PathEscape(ctx.Org.Organization.Name) + "/settings")
		return
	}

	if err := org_service.ChangeOrganizationVisibility(ctx, ctx.Org.Organization, visibility); err != nil {
		op.Fail(err)
		log.Error("ChangeOrganizationVisibility: %v", err)
		ctx.JSONError(ctx.Tr("error.occurred"))
		return
	}

	if stored, err := user_model.GetUserByID(ctx, ctx.Org.Organization.ID); err != nil {
		op.Error(err)
	} else {
		op.SetWebAttrs(attribute.String("org_visibility_after", stored.Visibility.String()))
	}
	op.Outcome("done")
	ctx.Flash.Success(ctx.Tr("org.settings.change_visibility_success", ctx.Org.Organization.Name))
	ctx.JSONRedirect(setting.AppSubURL + "/org/" + url.PathEscape(ctx.Org.Organization.Name) + "/settings")
}

// logWebhookOwner reads the webhook by id alone: its owner before the delete, or whether it is still stored after.
func logWebhookOwner(ctx *context.Context, op *webop.Op, hookID int64, before bool) {
	w, err := webhook.GetWebhookByID(ctx, hookID)
	switch {
	case webhook.IsErrWebhookNotExist(err):
		if !before {
			op.SetWebAttrs(attribute.Bool("webhook_exists_after", false))
		}
	case err != nil:
		op.Error(err)
	case before:
		op.SetWebAttrs(attribute.Int64("webhook_owner_id", w.OwnerID), attribute.Int64("webhook_repo_id", w.RepoID))
	default:
		op.SetWebAttrs(attribute.Bool("webhook_exists_after", true))
	}
}
