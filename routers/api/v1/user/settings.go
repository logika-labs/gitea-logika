// Copyright 2021 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package user

import (
	"net/http"

	user_model "gitea.dev/models/user"
	"gitea.dev/modules/optional"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/web"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/context"
	"gitea.dev/services/convert"
	user_service "gitea.dev/services/user"

	"go.opentelemetry.io/otel/attribute"
)

// GetUserSettings returns user settings
func GetUserSettings(ctx *context.APIContext) {
	// swagger:operation GET /user/settings user getUserSettings
	// ---
	// summary: Get user settings
	// produces:
	// - application/json
	// responses:
	//   "200":
	//     "$ref": "#/responses/UserSettings"
	span := utils.StartAPISpan(ctx, "api_read", attribute.String("api_operation", "user.GetUserSettings"))
	defer span.End()

	ctx.JSON(http.StatusOK, convert.User2UserSettings(ctx.Doer))
}

// UpdateUserSettings returns user settings
func UpdateUserSettings(ctx *context.APIContext) {
	// swagger:operation PATCH /user/settings user updateUserSettings
	// ---
	// summary: Update user settings
	// parameters:
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/UserSettingsOptions"
	// produces:
	// - application/json
	// responses:
	//   "200":
	//     "$ref": "#/responses/UserSettings"
	span := utils.StartAPISpan(ctx, "api_user_update_user_settings")
	defer span.End()

	form := web.GetForm[*api.UserSettingsOptions](ctx)

	opts := &user_service.UpdateOptions{
		FullName:            optional.FromPtr(form.FullName),
		Description:         optional.FromPtr(form.Description),
		Website:             optional.FromPtr(form.Website),
		Location:            optional.FromPtr(form.Location),
		Language:            optional.FromPtr(form.Language),
		Theme:               optional.FromPtr(form.Theme),
		DiffViewStyle:       optional.FromPtr(form.DiffViewStyle),
		KeepEmailPrivate:    optional.FromPtr(form.HideEmail),
		KeepActivityPrivate: optional.FromPtr(form.HideActivity),
	}
	var requested []attribute.KeyValue
	if form.HideEmail != nil {
		requested = append(requested, attribute.Bool("user_hide_email_requested", *form.HideEmail))
	}
	if form.HideActivity != nil {
		requested = append(requested, attribute.Bool("user_hide_activity_requested", *form.HideActivity))
	}
	if form.Theme != nil {
		requested = append(requested, attribute.String("user_theme_requested", *form.Theme))
	}
	if form.Language != nil {
		requested = append(requested, attribute.String("user_language_requested", *form.Language))
	}
	if form.DiffViewStyle != nil {
		requested = append(requested, attribute.String("user_diff_view_style_requested", *form.DiffViewStyle))
	}
	if form.FullName != nil {
		requested = append(requested, attribute.Int("user_full_name_length_requested", len(*form.FullName)))
	}
	span.LogAPIAttrs(requested...)

	if err := user_service.UpdateUser(ctx, ctx.Doer, opts); err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	if stored, err := user_model.GetUserByID(ctx, ctx.Doer.ID); err != nil {
		span.Fail(err)
	} else {
		span.LogAPIAttrs(
			attribute.Bool("user_hide_email_after", stored.KeepEmailPrivate),
			attribute.Bool("user_hide_activity_after", stored.KeepActivityPrivate),
			attribute.String("user_theme_after", stored.Theme),
			attribute.String("user_language_after", stored.Language),
			attribute.String("user_diff_view_style_after", stored.DiffViewStyle),
			attribute.Int("user_full_name_length_after", len(stored.FullName)),
		)
	}

	ctx.JSON(http.StatusOK, convert.User2UserSettings(ctx.Doer))
}
