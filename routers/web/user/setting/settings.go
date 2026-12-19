// Copyright 2025 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package setting

import (
	"net/http"
	"strconv"

	user_model "gitea.dev/models/user"
	"gitea.dev/modules/json"
	"gitea.dev/modules/setting"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
)

func SettingsCtxData(ctx *context.Context) {
	ctx.Data["PageIsUserSettings"] = true
	ctx.Data["EnablePackages"] = setting.Packages.Enabled
	ctx.Data["EnableNotifyMail"] = setting.Service.EnableNotifyMail
	ctx.Data["UserDisabledFeatures"] = user_model.DisabledFeaturesWithLoginType(ctx.Doer)
}

func UpdatePreferences(ctx *context.Context) {
	type preferencesForm struct {
		CodeViewShowFileTree bool `json:"codeViewShowFileTree"`
	}
	op := startUserSettingsOp(ctx, "preferences")
	defer op.End()
	form := &preferencesForm{}
	if err := json.NewDecoder(ctx.Req.Body).Decode(&form); err != nil {
		op.Outcome("refused_form_invalid")
		ctx.HTTPError(http.StatusBadRequest, "json decode failed")
		return
	}
	op.SetWebAttrs(attribute.Bool("code_view_show_file_tree_requested", form.CodeViewShowFileTree))
	if err := user_model.SetUserSetting(ctx, ctx.Doer.ID, user_model.SettingsKeyCodeViewShowFileTree, strconv.FormatBool(form.CodeViewShowFileTree)); err != nil {
		op.Fail(err) // the page still answers OK: a lost preference is not worth an error to the user
	} else if stored, err := user_model.GetUserSetting(ctx, ctx.Doer.ID, user_model.SettingsKeyCodeViewShowFileTree); err != nil {
		op.Error(err)
	} else {
		op.SetWebAttrs(attribute.Bool("code_view_show_file_tree_after", stored == "true"))
		op.Outcome("done")
	}
	ctx.JSONOK()
}
