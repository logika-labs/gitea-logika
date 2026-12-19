// Copyright 2020 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package admin

import (
	"net/http"

	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/git"
	"gitea.dev/modules/git/gitrepo"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/context"
	repo_service "gitea.dev/services/repository"

	"go.opentelemetry.io/otel/attribute"
)

// ListUnadoptedRepositories lists the unadopted repositories that match the provided names
func ListUnadoptedRepositories(ctx *context.APIContext) {
	// swagger:operation GET /admin/unadopted admin adminUnadoptedList
	// ---
	// summary: List unadopted repositories
	// produces:
	// - application/json
	// parameters:
	// - name: page
	//   in: query
	//   description: page number of results to return (1-based)
	//   type: integer
	// - name: limit
	//   in: query
	//   description: page size of results
	//   type: integer
	// - name: query
	//   in: query
	//   description: glob pattern of repositories to search for, in the form owner or owner/repo
	//   type: string
	// responses:
	//   "200":
	//     "$ref": "#/responses/StringSlice"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	span := utils.StartAPISpan(ctx, "api_read", attribute.String("api_operation", "admin.ListUnadoptedRepositories"))
	defer span.End()

	listOptions := utils.GetListOptions(ctx)
	if listOptions.Page == 0 {
		listOptions.Page = 1
	}
	repoNames, count, err := repo_service.ListUnadoptedRepositories(ctx, ctx.FormString("query"), &listOptions)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	utils.LogListed(ctx, "admin.ListUnadoptedRepositories", listOptions, len(repoNames), int64(count),
		attribute.Int64("list_keyword_length", int64(len(ctx.FormString("query")))))

	ctx.SetTotalCountHeader(count)

	ctx.JSON(http.StatusOK, repoNames)
}

// AdoptRepository will adopt an unadopted repository
func AdoptRepository(ctx *context.APIContext) {
	// swagger:operation POST /admin/unadopted/{owner}/{repo} admin adminAdoptRepository
	// ---
	// summary: Adopt unadopted files as a repository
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
	//   "403":
	//     "$ref": "#/responses/forbidden"
	span := utils.StartAPISpan(ctx, "api_admin_adopt_repository")
	defer span.End()

	ownerName := ctx.PathParam("username")
	repoName := ctx.PathParam("reponame")

	ctxUser, err := user_model.GetUserByName(ctx, ownerName)
	if err != nil {
		if user_model.IsErrUserNotExist(err) {
			span.Outcome("refused_owner_not_found")
			ctx.APIErrorNotFound()
			return
		}
		ctx.APIErrorInternal(err)
		return
	}
	span.LogAPIAttrs(attribute.Int64("user_id", ctxUser.ID))

	// check not a repo
	has, err := repo_model.IsRepositoryModelExist(ctx, ctxUser, repoName)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	exist, err := git.IsRepositoryExist(ctx, gitrepo.CodeRepoByName(ctxUser.Name, repoName))
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	span.LogAPIAttrs(attribute.Bool("repo_record_exists_before", has), attribute.Bool("repo_dir_exists_before", exist))
	if has || !exist {
		span.Outcome("refused_not_unadopted")
		ctx.APIErrorNotFound()
		return
	}
	adopted, err := repo_service.AdoptRepository(ctx, ctx.Doer, ctxUser, repo_service.CreateRepoOptions{
		Name:      repoName,
		IsPrivate: true,
	})
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	stored, err := repo_model.GetRepositoryByID(ctx, adopted.ID)
	if err != nil {
		span.Fail(err)
	} else {
		span.LogAPIAttrs(attribute.Int64("repo_id", stored.ID), attribute.Int64("repo_owner_id_after", stored.OwnerID), attribute.Bool("repo_is_private_after", stored.IsPrivate))
	}

	ctx.Status(http.StatusNoContent)
}

// DeleteUnadoptedRepository will delete an unadopted repository
func DeleteUnadoptedRepository(ctx *context.APIContext) {
	// swagger:operation DELETE /admin/unadopted/{owner}/{repo} admin adminDeleteUnadoptedRepository
	// ---
	// summary: Delete unadopted files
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
	//   "403":
	//     "$ref": "#/responses/forbidden"
	span := utils.StartAPISpan(ctx, "api_admin_delete_unadopted_repository")
	defer span.End()

	ownerName := ctx.PathParam("username")
	repoName := ctx.PathParam("reponame")

	ctxUser, err := user_model.GetUserByName(ctx, ownerName)
	if err != nil {
		if user_model.IsErrUserNotExist(err) {
			span.Outcome("refused_owner_not_found")
			ctx.APIErrorNotFound()
			return
		}
		ctx.APIErrorInternal(err)
		return
	}
	span.LogAPIAttrs(attribute.Int64("user_id", ctxUser.ID))

	// check not a repo
	has, err := repo_model.IsRepositoryModelExist(ctx, ctxUser, repoName)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	exist, err := git.IsRepositoryExist(ctx, gitrepo.CodeRepoByName(ctxUser.Name, repoName))
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	span.LogAPIAttrs(attribute.Bool("repo_record_exists_before", has), attribute.Bool("repo_dir_exists_before", exist))
	if has || !exist {
		span.Outcome("refused_not_unadopted")
		ctx.APIErrorNotFound()
		return
	}

	if err := repo_service.DeleteUnadoptedRepository(ctx, ctx.Doer, ctxUser, repoName); err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	if existsAfter, err := git.IsRepositoryExist(ctx, gitrepo.CodeRepoByName(ctxUser.Name, repoName)); err != nil {
		span.Fail(err)
	} else {
		span.LogAPIAttrs(attribute.Bool("git_repo_exists_after", existsAfter))
	}

	ctx.Status(http.StatusNoContent)
}
