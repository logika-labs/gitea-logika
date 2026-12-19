// Copyright 2020 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"net/http"

	repo_model "gitea.dev/models/repo"
	unit_model "gitea.dev/models/unit"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/context"
	"gitea.dev/services/convert"
	release_service "gitea.dev/services/release"

	"go.opentelemetry.io/otel/attribute"
)

// GetReleaseByTag get a single release of a repository by tag name
func GetReleaseByTag(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/releases/tags/{tag} repository repoGetReleaseByTag
	// ---
	// summary: Get a release by tag name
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
	// - name: tag
	//   in: path
	//   description: tag name of the release to get
	//   type: string
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/Release"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_read", attribute.String("api_operation", "repo.GetReleaseByTag"))
	defer span.End()

	tag := ctx.PathParam("tag")

	release, err := repo_model.GetRelease(ctx, ctx.Repo.Repository.ID, tag)
	if err != nil {
		if repo_model.IsErrReleaseNotExist(err) {
			ctx.APIErrorNotFound()
			return
		}
		ctx.APIErrorInternal(err)
		return
	}

	if release.IsTag {
		ctx.APIErrorNotFound()
		return
	}

	logRelease(ctx, release, "")
	if release.IsDraft { // only the users with write access can see draft releases
		logTokenRepoWriteScope(ctx)
		if !logReleaseDraftAccess(ctx, ctx.IsSigned && ctx.Repo.Permission.CanWrite(unit_model.TypeReleases)) {
			ctx.APIErrorNotFound()
			return
		}
	}

	if err = release.LoadAttributes(ctx); err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	ctx.JSON(http.StatusOK, convert.ToAPIRelease(ctx, ctx.Repo.Repository, release))
}

// DeleteReleaseByTag delete a release from a repository by tag name
func DeleteReleaseByTag(ctx *context.APIContext) {
	// swagger:operation DELETE /repos/{owner}/{repo}/releases/tags/{tag} repository repoDeleteReleaseByTag
	// ---
	// summary: Delete a release by tag name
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
	// - name: tag
	//   in: path
	//   description: tag name of the release to delete
	//   type: string
	//   required: true
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "422":
	//     "$ref": "#/responses/validationError"
	span := utils.StartAPISpan(ctx, "api_repo_delete_release_by_tag")
	defer span.End()

	tag := ctx.PathParam("tag")
	span.LogAPIAttrs(attribute.String("tag_name", tag), attribute.Int("unit_access_mode", int(ctx.Repo.Permission.UnitAccessMode(unit_model.TypeReleases))))

	release, err := repo_model.GetRelease(ctx, ctx.Repo.Repository.ID, tag)
	if err != nil {
		if repo_model.IsErrReleaseNotExist(err) {
			ctx.APIErrorNotFound()
			return
		}
		ctx.APIErrorInternal(err)
		return
	}
	logRelease(ctx, release, "")

	if release.IsTag {
		span.Outcome("refused_tag_only")
		ctx.APIErrorNotFound()
		return
	}

	if err = release_service.DeleteReleaseByID(ctx, ctx.Repo.Repository, release, ctx.Doer, false); err != nil {
		if release_service.IsErrProtectedTagName(err) {
			span.Outcome("refused_protected_tag")
			ctx.APIError(http.StatusUnprocessableEntity, "user not allowed to delete protected tag")
			return
		}
		ctx.APIErrorInternal(err)
		return
	}
	if after, err := repo_model.GetReleaseByID(ctx, release.ID); err == nil {
		logRelease(ctx, after, "_after")
		span.LogAPIAttrs(attribute.Bool("release_exists_after", !after.IsTag))
	} else if repo_model.IsErrReleaseNotExist(err) {
		span.LogAPIAttrs(attribute.Bool("release_exists_after", false))
	} else {
		span.Fail(err)
	}

	ctx.Status(http.StatusNoContent)
}
