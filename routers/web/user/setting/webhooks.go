// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package setting

import (
	"net/http"

	"gitea.dev/models/db"
	"gitea.dev/models/webhook"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/templates"
	"gitea.dev/services/audit"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
)

const (
	tplSettingsHooks templates.TplName = "user/settings/hooks"
)

// Webhooks render webhook list page
func Webhooks(ctx *context.Context) {
	ctx.Data["Title"] = ctx.Tr("settings_title")
	ctx.Data["PageIsSettingsHooks"] = true
	ctx.Data["BaseLink"] = setting.AppSubURL + "/user/settings/hooks"
	ctx.Data["BaseLinkNew"] = setting.AppSubURL + "/user/settings/hooks"
	ctx.Data["Description"] = ctx.Tr("settings.hooks.desc")

	ws, err := db.Find[webhook.Webhook](ctx, webhook.ListWebhookOptions{OwnerID: ctx.Doer.ID})
	if err != nil {
		ctx.ServerError("ListWebhooksByOpts", err)
		return
	}

	ctx.Data["Webhooks"] = ws
	ctx.HTML(http.StatusOK, tplSettingsHooks)
}

// DeleteWebhook response for delete webhook
func DeleteWebhook(ctx *context.Context) {
	op := startUserSettingsOp(ctx, "webhook_delete")
	defer op.End()
	id := ctx.FormInt64("id")
	op.SetWebAttrs(attribute.Int64("webhook_id", id))
	if found, err := webhook.GetWebhookByID(ctx, id); err == nil {
		op.SetWebAttrs(attribute.Int64("webhook_owner_id", found.OwnerID), attribute.Int64("webhook_repo_id", found.RepoID))
	}
	hook, err := webhook.GetWebhookByOwnerID(ctx, ctx.Doer.ID, id)
	if err != nil {
		if webhook.IsErrWebhookNotExist(err) {
			op.Outcome("refused_not_found")
		} else {
			op.Fail(err)
		}
		ctx.Flash.Error("GetWebhookByOwnerID: " + err.Error())
	} else if err := webhook.DeleteWebhookByOwnerID(ctx, ctx.Doer.ID, hook.ID); err != nil {
		op.Fail(err)
		ctx.Flash.Error("DeleteWebhookByOwnerID: " + err.Error())
	} else {
		if _, err := webhook.GetWebhookByID(ctx, hook.ID); err == nil {
			op.SetWebAttrs(attribute.Bool("webhook_exists_after", true))
		} else if webhook.IsErrWebhookNotExist(err) {
			op.SetWebAttrs(attribute.Bool("webhook_exists_after", false))
		} else {
			op.Error(err)
		}
		op.Outcome("done")
		audit.RecordScoped(ctx, ctx.Doer, nil, audit.WebhookRemove, "webhook", hook.URL)

		ctx.Flash.Success(ctx.Tr("repo.settings.webhook_deletion_success"))
	}

	ctx.JSONRedirect(setting.AppSubURL + "/user/settings/hooks")
}
