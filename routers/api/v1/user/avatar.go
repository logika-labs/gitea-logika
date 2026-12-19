// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package user

import (
	"encoding/base64"
	"net/http"

	user_model "gitea.dev/models/user"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/web"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/context"
	user_service "gitea.dev/services/user"

	"go.opentelemetry.io/otel/attribute"
)

// UpdateAvatar updates the Avatar of a User
func UpdateAvatar(ctx *context.APIContext) {
	// swagger:operation POST /user/avatar user userUpdateAvatar
	// ---
	// summary: Update Avatar
	// produces:
	// - application/json
	// parameters:
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/UpdateUserAvatarOption"
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	span := utils.StartAPISpan(ctx, "api_user_update_avatar")
	defer span.End()

	form := web.GetForm[*api.UpdateUserAvatarOption](ctx)
	span.LogAPIAttrs(attribute.Int("avatar_base64_length", len(form.Image)))

	content, err := base64.StdEncoding.DecodeString(form.Image)
	if err != nil {
		ctx.APIError(http.StatusBadRequest, err.Error())
		return
	}
	span.LogAPIAttrs(attribute.Int("avatar_bytes", len(content)))

	err = user_service.UploadAvatar(ctx, ctx.Doer, content)
	if err != nil {
		span.Fail(err) // an image that cannot be decoded is answered 500 as well
		ctx.APIErrorInternal(err)
		return
	}
	logStoredAvatar(ctx, span)

	ctx.Status(http.StatusNoContent)
}

// DeleteAvatar deletes the Avatar of a User
func DeleteAvatar(ctx *context.APIContext) {
	// swagger:operation DELETE /user/avatar user userDeleteAvatar
	// ---
	// summary: Delete Avatar
	// produces:
	// - application/json
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	span := utils.StartAPISpan(ctx, "api_user_delete_avatar")
	defer span.End()

	err := user_service.DeleteAvatar(ctx, ctx.Doer)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	logStoredAvatar(ctx, span)

	ctx.Status(http.StatusNoContent)
}

// logStoredAvatar reads the user's avatar state back from the database after the change.
func logStoredAvatar(ctx *context.APIContext, span *utils.APISpan) {
	stored, err := user_model.GetUserByID(ctx, ctx.Doer.ID)
	if err != nil {
		span.Fail(err)
		return
	}
	span.LogAPIAttrs(attribute.Bool("use_custom_avatar_after", stored.UseCustomAvatar), attribute.Bool("avatar_hash_set", stored.Avatar != ""))
}
