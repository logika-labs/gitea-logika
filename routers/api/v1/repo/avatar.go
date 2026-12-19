// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"encoding/base64"
	"net/http"

	repo_model "gitea.dev/models/repo"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/web"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/context"
	repo_service "gitea.dev/services/repository"

	"go.opentelemetry.io/otel/attribute"
)

// UpdateAvatar updates the Avatar of a Repo
func UpdateAvatar(ctx *context.APIContext) {
	// swagger:operation POST /repos/{owner}/{repo}/avatar repository repoUpdateAvatar
	// ---
	// summary: Update avatar
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repo
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repo
	//   type: string
	//   required: true
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/UpdateRepoAvatarOption"
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_repo_update_avatar", attribute.Bool("avatar_hash_set_before", ctx.Repo.Repository.Avatar != ""))
	defer span.End()
	defer logStoredRepoAvatar(ctx, span)

	form := web.GetForm[*api.UpdateRepoAvatarOption](ctx)
	span.LogAPIAttrs(attribute.Int64("avatar_base64_length", int64(len(form.Image))))

	content, err := base64.StdEncoding.DecodeString(form.Image)
	if err != nil {
		ctx.APIError(http.StatusBadRequest, err.Error())
		return
	}
	span.LogAPIAttrs(attribute.Int64("avatar_bytes", int64(len(content))))

	err = repo_service.UploadAvatar(ctx, ctx.Repo.Repository, content)
	if err != nil {
		ctx.APIErrorInternal(err)
	}

	ctx.Status(http.StatusNoContent)
}

// DeleteAvatar deletes the Avatar of a Repo
func DeleteAvatar(ctx *context.APIContext) {
	// swagger:operation DELETE /repos/{owner}/{repo}/avatar repository repoDeleteAvatar
	// ---
	// summary: Delete avatar
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repo
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repo
	//   type: string
	//   required: true
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_repo_delete_avatar", attribute.Bool("avatar_hash_set_before", ctx.Repo.Repository.Avatar != ""))
	defer span.End()
	defer logStoredRepoAvatar(ctx, span)

	err := repo_service.DeleteAvatar(ctx, ctx.Repo.Repository)
	if err != nil {
		ctx.APIErrorInternal(err)
	}

	ctx.Status(http.StatusNoContent)
}

// logStoredRepoAvatar reads the avatar back from the database, apart from the in-memory repository the service changed.
func logStoredRepoAvatar(ctx *context.APIContext, span *utils.APISpan) {
	repo, err := repo_model.GetRepositoryByID(ctx, ctx.Repo.Repository.ID)
	if err != nil {
		span.Fail(err)
		return
	}
	span.LogAPIAttrs(attribute.Bool("avatar_hash_set", repo.Avatar != ""))
}
