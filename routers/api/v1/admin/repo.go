// Copyright 2015 The Gogs Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package admin

import (
	"net/http"

	repo_model "gitea.dev/models/repo"
	"gitea.dev/modules/setting"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/web"
	"gitea.dev/routers/api/v1/repo"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
)

// CreateRepo api for creating a repository
func CreateRepo(ctx *context.APIContext) {
	// swagger:operation POST /admin/users/{username}/repos admin adminCreateRepo
	// ---
	// summary: Create a repository on behalf of a user
	// consumes:
	// - application/json
	// produces:
	// - application/json
	// parameters:
	// - name: username
	//   in: path
	//   description: username of the user who will own the created repository
	//   type: string
	//   required: true
	// - name: repository
	//   in: body
	//   required: true
	//   schema: { "$ref": "#/definitions/CreateRepoOption" }
	// responses:
	//   "201":
	//     "$ref": "#/responses/Repository"
	//   "400":
	//     "$ref": "#/responses/error"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "409":
	//     "$ref": "#/responses/error"
	//   "422":
	//     "$ref": "#/responses/validationError"
	span := utils.StartAPISpan(ctx, "api_admin_create_repo")
	defer span.End()

	form := web.GetForm[*api.CreateRepoOption](ctx)
	span.LogAPIAttrs(attribute.Int64("user_id", ctx.ContextUser.ID), attribute.Bool("is_private_requested", form.Private),
		attribute.Bool("repo_force_private", setting.Repository.ForcePrivate))

	repo.CreateUserRepo(ctx, ctx.ContextUser, *form)
	if ctx.Resp.WrittenStatus() != http.StatusCreated {
		return
	}
	if stored, err := repo_model.GetRepositoryByName(ctx, ctx.ContextUser.ID, form.Name); err != nil {
		span.Fail(err)
	} else {
		span.LogAPIAttrs(attribute.Int64("repo_id", stored.ID), attribute.Int64("repo_owner_id_after", stored.OwnerID),
			attribute.Bool("repo_is_private_after", stored.IsPrivate))
	}
}
