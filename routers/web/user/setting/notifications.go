// Copyright 2025 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package setting

import (
	"net/http"

	"gitea.dev/models/unit"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/optional"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/templates"
	"gitea.dev/services/context"
	"gitea.dev/services/user"

	"go.opentelemetry.io/otel/attribute"
)

const tplSettingsNotifications templates.TplName = "user/settings/notifications"

// Notifications render user's notifications settings
func Notifications(ctx *context.Context) {
	if !setting.Service.EnableNotifyMail {
		ctx.NotFound(nil)
		return
	}

	ctx.Data["Title"] = ctx.Tr("notifications")
	ctx.Data["PageIsSettingsNotifications"] = true
	ctx.Data["EmailNotificationsPreference"] = ctx.Doer.EmailNotificationsPreference

	actionsEmailPref, err := user_model.GetUserSetting(ctx, ctx.Doer.ID, user_model.SettingsKeyEmailNotificationGiteaActions, user_model.SettingEmailNotificationGiteaActionsFailureOnly)
	if err != nil {
		ctx.ServerError("GetUserSetting", err)
		return
	}
	ctx.Data["ActionsEmailNotificationsPreference"] = actionsEmailPref

	ctx.HTML(http.StatusOK, tplSettingsNotifications)
}

// NotificationsEmailPost set user's email notification preference
func NotificationsEmailPost(ctx *context.Context) {
	op := startUserSettingsOp(ctx, "email_notifications")
	defer func() {
		op.SetWebAttrs(attribute.String("email_notifications_preference_after", ctx.Doer.EmailNotificationsPreference))
		op.End()
	}()
	preference := ctx.FormString("preference")
	op.SetWebAttrs(attribute.Bool("notify_mail_enabled", setting.Service.EnableNotifyMail), attribute.String("email_notifications_preference_requested", preference))
	if !setting.Service.EnableNotifyMail {
		op.Outcome("refused_feature_disabled")
		ctx.NotFound(nil)
		return
	}

	if !(preference == user_model.EmailNotificationsEnabled ||
		preference == user_model.EmailNotificationsOnMention ||
		preference == user_model.EmailNotificationsDisabled ||
		preference == user_model.EmailNotificationsAndYourOwn) {
		op.Outcome("refused_invalid")
		ctx.Flash.Error(ctx.Tr("invalid_data", preference))
		ctx.Redirect(setting.AppSubURL + "/user/settings/notifications")
		return
	}
	opts := &user.UpdateOptions{
		EmailNotificationsPreference: optional.Some(preference),
	}
	if err := user.UpdateUser(ctx, ctx.Doer, opts); err != nil {
		op.Fail(err)
		ctx.ServerError("UpdateUser", err)
		return
	}
	op.Outcome("done")
	ctx.Flash.Success(ctx.Tr("settings.email_preference_set_success"))
	ctx.Redirect(setting.AppSubURL + "/user/settings/notifications")
}

// NotificationsActionsEmailPost set user's email notification preference on Gitea Actions
func NotificationsActionsEmailPost(ctx *context.Context) {
	op := startUserSettingsOp(ctx, "actions_email_notifications")
	defer op.End()
	preference := ctx.FormString("preference")
	op.SetWebAttrs(attribute.Bool("actions_enabled", setting.Actions.Enabled && !unit.TypeActions.UnitGlobalDisabled()), attribute.String("actions_email_preference_requested", preference))
	if !setting.Actions.Enabled || unit.TypeActions.UnitGlobalDisabled() {
		op.Outcome("refused_feature_disabled")
		ctx.NotFound(nil)
		return
	}

	if !(preference == user_model.SettingEmailNotificationGiteaActionsAll ||
		preference == user_model.SettingEmailNotificationGiteaActionsDisabled ||
		preference == user_model.SettingEmailNotificationGiteaActionsFailureOnly) {
		op.Outcome("refused_invalid")
		ctx.Flash.Error(ctx.Tr("invalid_data", preference))
		ctx.Redirect(setting.AppSubURL + "/user/settings/notifications")
		return
	}
	if err := user_model.SetUserSetting(ctx, ctx.Doer.ID, user_model.SettingsKeyEmailNotificationGiteaActions, preference); err != nil {
		op.Fail(err)
		ctx.ServerError("SetUserSetting", err)
		return
	}
	if stored, err := user_model.GetUserSetting(ctx, ctx.Doer.ID, user_model.SettingsKeyEmailNotificationGiteaActions); err != nil {
		op.Error(err)
	} else {
		op.SetWebAttrs(attribute.String("actions_email_preference_after", stored))
	}
	op.Outcome("done")
	ctx.Flash.Success(ctx.Tr("settings.email_preference_set_success"))
	ctx.Redirect(setting.AppSubURL + "/user/settings/notifications")
}
