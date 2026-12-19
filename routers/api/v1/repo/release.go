// Copyright 2016 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"net/http"
	"strings"

	auth_model "gitea.dev/models/auth"
	"gitea.dev/models/db"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unit"
	"gitea.dev/modules/git"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/util"
	"gitea.dev/modules/web"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/context"
	"gitea.dev/services/convert"
	release_service "gitea.dev/services/release"

	"go.opentelemetry.io/otel/attribute"
)

func canAccessReleaseDraft(ctx *context.APIContext) bool {
	if !ctx.IsSigned || !ctx.Repo.Permission.CanWrite(unit.TypeReleases) {
		return false
	}
	scope, hasApiTokenScope := ctx.Data["ApiTokenScope"].(auth_model.AccessTokenScope)
	if !hasApiTokenScope {
		// not API token request, the request is from a user session with write access
		return true
	}
	requiredScopes := auth_model.GetRequiredScopes(auth_model.Write, auth_model.AccessTokenScopeCategoryRepository)
	allow, _ := scope.HasScope(requiredScopes...) // err (invalid token) can be safely ignored
	utils.LogCurrentAPIAttrs(ctx, attribute.Bool("token_scope_repo_write", allow))
	return allow
}

func logTokenRepoWriteScope(ctx *context.APIContext) {
	if scope, ok := ctx.Data["ApiTokenScope"].(auth_model.AccessTokenScope); ok {
		allow, _ := scope.HasScope(auth_model.GetRequiredScopes(auth_model.Write, auth_model.AccessTokenScopeCategoryRepository)...)
		utils.LogCurrentAPIAttrs(ctx, attribute.Bool("token_scope_repo_write", allow))
	}
}

func logReleaseDraftAccess(ctx *context.APIContext, visible bool) bool {
	utils.LogCurrentAPIAttrs(ctx,
		attribute.Bool("is_signed_in", ctx.IsSigned),
		attribute.Int("unit_access_mode", int(ctx.Repo.Permission.UnitAccessMode(unit.TypeReleases))),
		attribute.Bool("release_drafts_visible", visible),
	)
	return visible
}

func logRelease(ctx *context.APIContext, rel *repo_model.Release, suffix string) {
	utils.LogCurrentAPIAttrs(ctx,
		attribute.Int64("release_id", rel.ID),
		attribute.Int64("release_repo_id"+suffix, rel.RepoID),
		attribute.Bool("release_is_draft"+suffix, rel.IsDraft),
		attribute.Bool("release_is_tag"+suffix, rel.IsTag),
	)
}

// GetRelease get a single release of a repository
func GetRelease(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/releases/{id} repository repoGetRelease
	// ---
	// summary: Get a release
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
	// - name: id
	//   in: path
	//   description: id of the release to get
	//   type: integer
	//   format: int64
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/Release"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_read", attribute.String("api_operation", "repo.GetRelease"))
	defer span.End()

	id := ctx.PathParamInt64("id")
	release, err := repo_model.GetReleaseForRepoByID(ctx, ctx.Repo.Repository.ID, id)
	if err != nil && !repo_model.IsErrReleaseNotExist(err) {
		ctx.APIErrorInternal(err)
		return
	}
	if err != nil && repo_model.IsErrReleaseNotExist(err) || release.IsTag {
		ctx.APIErrorNotFound()
		return
	}

	logRelease(ctx, release, "")
	if release.IsDraft && !logReleaseDraftAccess(ctx, canAccessReleaseDraft(ctx)) { // only the users with write access can see draft releases
		ctx.APIErrorNotFound()
		return
	}

	if err := release.LoadAttributes(ctx); err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	ctx.JSON(http.StatusOK, convert.ToAPIRelease(ctx, ctx.Repo.Repository, release))
}

// GetLatestRelease gets the most recent non-prerelease, non-draft release of a repository, sorted by created_at
func GetLatestRelease(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/releases/latest repository repoGetLatestRelease
	// ---
	// summary: Gets the most recent non-prerelease, non-draft release of a repository, sorted by created_at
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
	//   "200":
	//     "$ref": "#/responses/Release"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_read", attribute.String("api_operation", "repo.GetLatestRelease"))
	defer span.End()

	release, err := repo_model.GetLatestReleaseByRepoID(ctx, ctx.Repo.Repository.ID)
	if err != nil && !repo_model.IsErrReleaseNotExist(err) {
		ctx.APIErrorInternal(err)
		return
	}
	if err != nil && repo_model.IsErrReleaseNotExist(err) ||
		release.IsTag || release.RepoID != ctx.Repo.Repository.ID {
		ctx.APIErrorNotFound()
		return
	}

	if err := release.LoadAttributes(ctx); err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	ctx.JSON(http.StatusOK, convert.ToAPIRelease(ctx, ctx.Repo.Repository, release))
}

// ListReleases list a repository's releases
func ListReleases(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/releases repository repoListReleases
	// ---
	// summary: List a repo's releases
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
	// - name: draft
	//   in: query
	//   description: filter (exclude / include) drafts, if you don't have repo write access none will show
	//   type: boolean
	// - name: pre-release
	//   in: query
	//   description: filter (exclude / include) pre-releases
	//   type: boolean
	// - name: tag_filter
	//   in: query
	//   description: 'filter releases by tag. supports "*" as a wildcard (for example: v1*, *beta, *rc*).'
	//   type: string
	// - name: page
	//   in: query
	//   description: page number of results to return (1-based)
	//   type: integer
	// - name: limit
	//   in: query
	//   description: page size of results
	//   type: integer
	// responses:
	//   "200":
	//     "$ref": "#/responses/ReleaseList"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_repo_list_releases")
	defer span.End()

	listOptions := utils.GetListOptions(ctx)
	if ctx.Written() {
		return
	}
	opts := repo_model.FindReleasesOptions{
		ListOptions:   listOptions,
		IncludeDrafts: logReleaseDraftAccess(ctx, canAccessReleaseDraft(ctx)),
		IncludeTags:   false,
		IsDraft:       ctx.FormOptionalBool("draft"),
		IsPreRelease:  ctx.FormOptionalBool("pre-release"),
		RepoID:        ctx.Repo.Repository.ID,
		TagFilter:     ctx.FormString("tag_filter"),
	}

	span.LogAPIAttrs(attribute.String("release_filter_draft", optionalBoolString(opts.IsDraft)),
		attribute.String("release_filter_prerelease", optionalBoolString(opts.IsPreRelease)), attribute.String("release_tag_filter", opts.TagFilter),
		attribute.Int("list_page", listOptions.Page), attribute.Int("list_page_size", listOptions.PageSize))

	releases, err := db.Find[repo_model.Release](ctx, opts)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	var drafts, prereleases, tags, otherRepo, tagFilterMissed int
	rels := make([]*api.Release, len(releases))
	for i, release := range releases {
		if err := release.LoadAttributes(ctx); err != nil {
			ctx.APIErrorInternal(err)
			return
		}
		drafts += util.Iif(release.IsDraft, 1, 0)
		prereleases += util.Iif(release.IsPrerelease, 1, 0)
		tags += util.Iif(release.IsTag, 1, 0)
		otherRepo += util.Iif(release.RepoID != ctx.Repo.Repository.ID, 1, 0)
		tagFilterMissed += util.Iif(!containsGlob(strings.ToLower(release.TagName), strings.ToLower(opts.TagFilter)), 1, 0)
		rels[i] = convert.ToAPIRelease(ctx, ctx.Repo.Repository, release)
	}

	filteredCount, err := db.Count[repo_model.Release](ctx, opts)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	span.LogAPIAttrs(attribute.Int("list_items_returned", len(releases)), attribute.Int64("list_total", filteredCount),
		attribute.Int("releases_draft_returned", drafts), attribute.Int("releases_prerelease_returned", prereleases),
		attribute.Int("releases_tag_returned", tags), attribute.Int("releases_other_repo_returned", otherRepo),
		attribute.Int("releases_tag_filter_missed_returned", tagFilterMissed))

	ctx.SetLinkHeader(filteredCount, listOptions.PageSize)
	ctx.SetTotalCountHeader(filteredCount)
	ctx.JSON(http.StatusOK, rels)
}

// CreateRelease create a release
func CreateRelease(ctx *context.APIContext) {
	// swagger:operation POST /repos/{owner}/{repo}/releases repository repoCreateRelease
	// ---
	// summary: Create a release
	// consumes:
	// - application/json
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
	//     "$ref": "#/definitions/CreateReleaseOption"
	// responses:
	//   "201":
	//     "$ref": "#/responses/Release"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "409":
	//     "$ref": "#/responses/error"
	//   "422":
	//     "$ref": "#/responses/validationError"
	span := utils.StartAPISpan(ctx, "api_repo_create_release")
	defer span.End()

	form := web.GetForm[*api.CreateReleaseOption](ctx)
	if ctx.Repo.Repository.IsEmpty {
		ctx.APIError(http.StatusUnprocessableEntity, "repo is empty")
		return
	}
	span.LogAPIAttrs(attribute.Bool("release_is_draft_requested", form.IsDraft))
	rel, err := repo_model.GetRelease(ctx, ctx.Repo.Repository.ID, form.TagName)
	if err == nil {
		logRelease(ctx, rel, "")
	}
	if err != nil {
		if !repo_model.IsErrReleaseNotExist(err) {
			ctx.APIErrorInternal(err)
			return
		}
		// If target is not provided use default branch
		if len(form.Target) == 0 {
			form.Target = ctx.Repo.Repository.DefaultBranch
		}
		rel = &repo_model.Release{
			RepoID:       ctx.Repo.Repository.ID,
			PublisherID:  ctx.Doer.ID,
			Publisher:    ctx.Doer,
			TagName:      form.TagName,
			Target:       form.Target,
			Title:        form.Title,
			Note:         form.Note,
			IsDraft:      form.IsDraft,
			IsPrerelease: form.IsPrerelease,
			IsTag:        false,
			Repo:         ctx.Repo.Repository,
		}
		// GitHub doesn't have "tag_message", GitLab has: https://docs.gitlab.com/api/releases/#create-a-release
		// It doesn't need to be the same as the "release note"
		if err := release_service.CreateRelease(ctx, ctx.Repo.GitRepo, rel, nil, form.TagMessage); err != nil {
			if repo_model.IsErrReleaseAlreadyExist(err) {
				ctx.APIError(http.StatusConflict, err.Error())
			} else if release_service.IsErrProtectedTagName(err) {
				ctx.APIError(http.StatusUnprocessableEntity, err.Error())
			} else if git.IsErrNotExist(err) {
				ctx.APIError(http.StatusNotFound, "target not found")
			} else {
				ctx.APIErrorInternal(err)
			}
			return
		}
	} else {
		if !rel.IsTag {
			ctx.APIError(http.StatusConflict, "Release is has no Tag")
			return
		}

		rel.Title = form.Title
		rel.Note = form.Note
		rel.IsDraft = form.IsDraft
		rel.IsPrerelease = form.IsPrerelease
		rel.PublisherID = ctx.Doer.ID
		rel.IsTag = false
		rel.Repo = ctx.Repo.Repository
		rel.Publisher = ctx.Doer
		rel.Target = form.Target

		if err = release_service.UpdateRelease(ctx, ctx.Doer, ctx.Repo.GitRepo, rel, nil, nil, nil); err != nil {
			ctx.APIErrorInternal(err)
			return
		}
	}
	if stored, err := repo_model.GetReleaseByID(ctx, rel.ID); err == nil {
		logRelease(ctx, stored, "_after")
		span.LogAPIAttrs(attribute.Int64("release_publisher_id_after", stored.PublisherID))
	} else {
		span.Fail(err)
	}
	ctx.JSON(http.StatusCreated, convert.ToAPIRelease(ctx, ctx.Repo.Repository, rel))
}

// EditRelease edit a release
func EditRelease(ctx *context.APIContext) {
	// swagger:operation PATCH /repos/{owner}/{repo}/releases/{id} repository repoEditRelease
	// ---
	// summary: Update a release
	// consumes:
	// - application/json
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
	// - name: id
	//   in: path
	//   description: id of the release to edit
	//   type: integer
	//   format: int64
	//   required: true
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/EditReleaseOption"
	// responses:
	//   "200":
	//     "$ref": "#/responses/Release"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_repo_edit_release")
	defer span.End()

	form := web.GetForm[*api.EditReleaseOption](ctx)
	id := ctx.PathParamInt64("id")
	rel, err := repo_model.GetReleaseForRepoByID(ctx, ctx.Repo.Repository.ID, id)
	if err != nil && !repo_model.IsErrReleaseNotExist(err) {
		ctx.APIErrorInternal(err)
		return
	}
	if err != nil && repo_model.IsErrReleaseNotExist(err) || rel.IsTag {
		ctx.APIErrorNotFound()
		return
	}

	logRelease(ctx, rel, "")
	if form.IsDraft != nil {
		span.LogAPIAttrs(attribute.Bool("release_is_draft_requested", *form.IsDraft))
	}
	if len(form.TagName) > 0 {
		rel.TagName = form.TagName
	}
	if len(form.Target) > 0 {
		rel.Target = form.Target
	}
	if len(form.Title) > 0 {
		rel.Title = form.Title
	}
	if len(form.Note) > 0 {
		rel.Note = form.Note
	}
	if form.IsDraft != nil {
		rel.IsDraft = *form.IsDraft
	}
	if form.IsPrerelease != nil {
		rel.IsPrerelease = *form.IsPrerelease
	}
	if err := release_service.UpdateRelease(ctx, ctx.Doer, ctx.Repo.GitRepo, rel, nil, nil, nil); err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	// reload data from database
	rel, err = repo_model.GetReleaseByID(ctx, id)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	logRelease(ctx, rel, "_after")
	if err := rel.LoadAttributes(ctx); err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	ctx.JSON(http.StatusOK, convert.ToAPIRelease(ctx, ctx.Repo.Repository, rel))
}

// DeleteRelease delete a release from a repository
func DeleteRelease(ctx *context.APIContext) {
	// swagger:operation DELETE /repos/{owner}/{repo}/releases/{id} repository repoDeleteRelease
	// ---
	// summary: Delete a release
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
	// - name: id
	//   in: path
	//   description: id of the release to delete
	//   type: integer
	//   format: int64
	//   required: true
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "422":
	//     "$ref": "#/responses/validationError"
	span := utils.StartAPISpan(ctx, "api_repo_delete_release")
	defer span.End()

	id := ctx.PathParamInt64("id")
	rel, err := repo_model.GetReleaseForRepoByID(ctx, ctx.Repo.Repository.ID, id)
	if err != nil && !repo_model.IsErrReleaseNotExist(err) {
		ctx.APIErrorInternal(err)
		return
	}
	if err != nil && repo_model.IsErrReleaseNotExist(err) || rel.IsTag {
		ctx.APIErrorNotFound()
		return
	}
	logRelease(ctx, rel, "")
	if err := release_service.DeleteReleaseByID(ctx, ctx.Repo.Repository, rel, ctx.Doer, false); err != nil {
		if release_service.IsErrProtectedTagName(err) {
			ctx.APIError(http.StatusUnprocessableEntity, "user not allowed to delete protected tag")
			return
		}
		ctx.APIErrorInternal(err)
		return
	}
	// without deleting the tag, the release row stays as a bare tag
	if after, err := repo_model.GetReleaseByID(ctx, id); err == nil {
		logRelease(ctx, after, "_after")
		span.LogAPIAttrs(attribute.Bool("release_exists_after", !after.IsTag))
	} else if repo_model.IsErrReleaseNotExist(err) {
		span.LogAPIAttrs(attribute.Bool("release_exists_after", false))
	} else {
		span.Fail(err)
	}
	ctx.Status(http.StatusNoContent)
}

// containsGlob reports whether s contains the pattern's parts in order, "*" matching any run.
func containsGlob(s, pattern string) bool {
	for part := range strings.SplitSeq(pattern, "*") {
		i := strings.Index(s, part)
		if i < 0 {
			return false
		}
		s = s[i+len(part):]
	}
	return true
}
