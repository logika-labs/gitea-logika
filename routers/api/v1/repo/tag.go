// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	audit_model "gitea.dev/models/audit"
	"gitea.dev/models/db"
	git_model "gitea.dev/models/git"
	"gitea.dev/models/organization"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unit"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/git"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/web"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/audit"
	"gitea.dev/services/context"
	"gitea.dev/services/convert"
	release_service "gitea.dev/services/release"

	"go.opentelemetry.io/otel/attribute"
)

// ListTags list all the tags of a repository
func ListTags(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/tags repository repoListTags
	// ---
	// summary: List a repository's tags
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
	// - name: page
	//   in: query
	//   description: page number of results to return (1-based)
	//   type: integer
	// - name: limit
	//   in: query
	//   description: page size of results, default maximum page size is 50
	//   type: integer
	// responses:
	//   "200":
	//     "$ref": "#/responses/TagList"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_read", attribute.String("api_operation", "repo.ListTags"))
	defer span.End()

	listOpts := utils.GetListOptions(ctx)

	tags, total, err := ctx.Repo.GitRepo.GetTagInfos(ctx, listOpts.Page, listOpts.PageSize)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	apiTags := make([]*api.Tag, len(tags))
	for i := range tags {
		apiTags[i] = convert.ToTag(ctx.Repo.Repository, tags[i])
	}

	ctx.SetTotalCountHeader(int64(total))
	ctx.JSON(http.StatusOK, &apiTags)
}

// GetAnnotatedTag get the tag of a repository.
func GetAnnotatedTag(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/git/tags/{sha} repository GetAnnotatedTag
	// ---
	// summary: Gets the tag object of an annotated tag (not lightweight tags)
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
	// - name: sha
	//   in: path
	//   description: sha of the tag. The Git tags API only supports annotated tag objects, not lightweight tags.
	//   type: string
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/AnnotatedTag"
	//   "400":
	//     "$ref": "#/responses/error"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_read", attribute.String("api_operation", "repo.GetAnnotatedTag"))
	defer span.End()

	sha := ctx.PathParam("sha")
	if len(sha) == 0 {
		ctx.APIError(http.StatusBadRequest, "SHA not provided")
		return
	}

	tag, err := ctx.Repo.GitRepo.GetAnnotatedTag(ctx, sha)
	if err != nil {
		ctx.APIError(http.StatusBadRequest, err.Error())
		return
	}

	commit, err := ctx.Repo.GitRepo.GetTagCommit(ctx, tag.Name)
	if err != nil {
		ctx.APIError(http.StatusBadRequest, err.Error())
		return
	}
	ctx.JSON(http.StatusOK, convert.ToAnnotatedTag(ctx, ctx.Repo.Repository, tag, commit))
}

// GetTag get the tag of a repository
func GetTag(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/tags/{tag} repository repoGetTag
	// ---
	// summary: Get the tag of a repository by tag name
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
	//   description: name of tag
	//   type: string
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/Tag"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_read", attribute.String("api_operation", "repo.GetTag"))
	defer span.End()

	tagName := ctx.PathParam("*")

	tag, err := ctx.Repo.GitRepo.GetTag(ctx, tagName)
	if err != nil {
		ctx.APIErrorNotFound("tag doesn't exist: " + tagName)
		return
	}
	ctx.JSON(http.StatusOK, convert.ToTag(ctx.Repo.Repository, tag))
}

// CreateTag create a new git tag in a repository
func CreateTag(ctx *context.APIContext) {
	// swagger:operation POST /repos/{owner}/{repo}/tags repository repoCreateTag
	// ---
	// summary: Create a new git tag in a repository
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
	//     "$ref": "#/definitions/CreateTagOption"
	// responses:
	//   "200":
	//     "$ref": "#/responses/Tag"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "405":
	//     "$ref": "#/responses/empty"
	//   "409":
	//     "$ref": "#/responses/conflict"
	//   "422":
	//     "$ref": "#/responses/validationError"
	//   "423":
	//     "$ref": "#/responses/repoArchivedError"
	span := utils.StartAPISpan(ctx, "api_repo_create_tag")
	defer span.End()

	form := web.GetForm[*api.CreateTagOption](ctx)
	span.LogAPIAttrs(attribute.String("tag_name", form.TagName), attribute.String("tag_target_requested", form.Target),
		attribute.Bool("annotated", form.Message != ""), attribute.Int("code_access_mode", int(ctx.Repo.Permission.UnitAccessMode(unit.TypeCode))))

	// If target is not provided use default branch
	if len(form.Target) == 0 {
		form.Target = ctx.Repo.Repository.DefaultBranch
	}

	commit, err := ctx.Repo.GitRepo.GetCommit(ctx, form.Target)
	if err != nil {
		if !git.IsErrNotExist(err) {
			span.Fail(err)
		}
		span.Outcome("refused_target_not_found")
		ctx.APIError(http.StatusNotFound, fmt.Sprintf("target not found: %v", err))
		return
	}
	span.LogAPIAttrs(attribute.String("source_commit_sha", commit.ID.String()))

	if err := release_service.CreateNewTag(ctx, ctx.Doer, ctx.Repo.Repository, commit.ID.String(), form.TagName, form.Message); err != nil {
		if release_service.IsErrTagAlreadyExists(err) {
			span.Outcome("refused_tag_exists")
			ctx.APIError(http.StatusConflict, err.Error())
			return
		}
		if release_service.IsErrProtectedTagName(err) {
			span.Outcome("refused_protected_tag")
			ctx.APIError(http.StatusUnprocessableEntity, "user not allowed to create protected tag")
			return
		}

		ctx.APIErrorInternal(err)
		return
	}

	tag, err := ctx.Repo.GitRepo.GetTag(ctx, form.TagName)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	span.LogAPIAttrs(attribute.String("tag_commit_sha", tag.Object.String()))
	ctx.JSON(http.StatusCreated, convert.ToTag(ctx.Repo.Repository, tag))
}

// DeleteTag delete a specific tag of in a repository by name
func DeleteTag(ctx *context.APIContext) {
	// swagger:operation DELETE /repos/{owner}/{repo}/tags/{tag} repository repoDeleteTag
	// ---
	// summary: Delete a repository's tag by name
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
	//   description: name of tag to delete
	//   type: string
	//   required: true
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "405":
	//     "$ref": "#/responses/empty"
	//   "409":
	//     "$ref": "#/responses/conflict"
	//   "422":
	//     "$ref": "#/responses/validationError"
	//   "423":
	//     "$ref": "#/responses/repoArchivedError"
	span := utils.StartAPISpan(ctx, "api_repo_delete_tag")
	defer span.End()

	tagName := ctx.PathParam("*")
	span.LogAPIAttrs(attribute.String("tag_name", tagName), attribute.Int("code_access_mode", int(ctx.Repo.Permission.UnitAccessMode(unit.TypeCode))))

	tag, err := repo_model.GetRelease(ctx, ctx.Repo.Repository.ID, tagName)
	if err != nil {
		if repo_model.IsErrReleaseNotExist(err) {
			ctx.APIErrorNotFound()
			return
		}
		ctx.APIErrorInternal(err)
		return
	}
	logRelease(ctx, tag, "")

	if !tag.IsTag {
		span.Outcome("refused_tag_has_release")
		ctx.APIError(http.StatusConflict, "a tag attached to a release cannot be deleted directly")
		return
	}

	if err = release_service.DeleteReleaseByID(ctx, ctx.Repo.Repository, tag, ctx.Doer, true); err != nil {
		if release_service.IsErrProtectedTagName(err) {
			span.Outcome("refused_protected_tag")
			ctx.APIError(http.StatusUnprocessableEntity, "user not allowed to delete protected tag")
			return
		}
		ctx.APIErrorInternal(err)
		return
	}
	rowsLeft, err := db.Count[repo_model.Release](ctx, repo_model.FindReleasesOptions{RepoID: ctx.Repo.Repository.ID, TagNames: []string{tagName}, IncludeDrafts: true, IncludeTags: true})
	if err != nil {
		span.Fail(err)
	}
	span.LogAPIAttrs(attribute.Bool("git_tag_exists_after", ctx.Repo.GitRepo.IsTagExist(ctx, tagName)), attribute.Int64("release_rows_for_tag_after", rowsLeft))

	ctx.Status(http.StatusNoContent)
}

// ListTagProtection lists tag protections for a repo
func ListTagProtection(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/tag_protections repository repoListTagProtection
	// ---
	// summary: List tag protections for a repository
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
	//     "$ref": "#/responses/TagProtectionList"
	span := utils.StartAPISpan(ctx, "api_read", attribute.String("api_operation", "repo.ListTagProtection"))
	defer span.End()

	repo := ctx.Repo.Repository
	pts, err := git_model.GetProtectedTags(ctx, repo.ID)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	apiPts := make([]*api.TagProtection, len(pts))
	for i := range pts {
		apiPts[i] = convert.ToTagProtection(ctx, pts[i], repo)
	}

	ctx.JSON(http.StatusOK, apiPts)
}

// GetTagProtection gets a tag protection
func GetTagProtection(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/tag_protections/{id} repository repoGetTagProtection
	// ---
	// summary: Get a specific tag protection for the repository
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
	//   description: id of the tag protect to get
	//   type: integer
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/TagProtection"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_read", attribute.String("api_operation", "repo.GetTagProtection"))
	defer span.End()

	repo := ctx.Repo.Repository
	id := ctx.PathParamInt64("id")
	pt, err := git_model.GetProtectedTagByID(ctx, id)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	if pt == nil || repo.ID != pt.RepoID {
		ctx.APIErrorNotFound()
		return
	}

	ctx.JSON(http.StatusOK, convert.ToTagProtection(ctx, pt, repo))
}

// CreateTagProtection creates a tag protection for a repo
func CreateTagProtection(ctx *context.APIContext) {
	// swagger:operation POST /repos/{owner}/{repo}/tag_protections repository repoCreateTagProtection
	// ---
	// summary: Create a tag protections for a repository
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
	//     "$ref": "#/definitions/CreateTagProtectionOption"
	// responses:
	//   "201":
	//     "$ref": "#/responses/TagProtection"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "422":
	//     "$ref": "#/responses/validationError"
	//   "423":
	//     "$ref": "#/responses/repoArchivedError"
	span := utils.StartAPISpan(ctx, "api_repo_create_tag_protection")
	defer span.End()

	form := web.GetForm[*api.CreateTagProtectionOption](ctx)
	repo := ctx.Repo.Repository

	namePattern := strings.TrimSpace(form.NamePattern)
	span.LogAPIAttrs(attribute.String("protected_tag_pattern_requested", namePattern),
		attribute.Int("allowlist_users_requested", len(form.WhitelistUsernames)), attribute.Int("allowlist_teams_requested", len(form.WhitelistTeams)),
		attribute.Bool("owner_is_org", repo.Owner.IsOrganization()), attribute.Int("repo_access_mode", int(ctx.Repo.Permission.AccessMode)))
	if namePattern == "" {
		span.Outcome("refused_empty_pattern")
		ctx.APIError(http.StatusBadRequest, "name_pattern are empty")
		return
	}

	if len(form.WhitelistUsernames) == 0 && len(form.WhitelistTeams) == 0 {
		span.Outcome("refused_empty_allowlist")
		ctx.APIError(http.StatusBadRequest, "both whitelist_usernames and whitelist_teams are empty")
		return
	}

	pt, err := git_model.GetProtectedTagByNamePattern(ctx, repo.ID, namePattern)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	span.LogAPIAttrs(attribute.Bool("protected_tag_exists_before", pt != nil))
	if pt != nil {
		span.Outcome("refused_pattern_exists")
		ctx.APIError(http.StatusForbidden, "Tag protection already exist")
		return
	}

	var whitelistUsers, whitelistTeams []int64
	whitelistUsers, err = user_model.GetUserIDsByNames(ctx, form.WhitelistUsernames, false)
	if err != nil {
		if user_model.IsErrUserNotExist(err) {
			span.Outcome("refused_unknown_user")
			ctx.APIError(http.StatusUnprocessableEntity, err.Error())
			return
		}
		ctx.APIErrorInternal(err)
		return
	}

	if repo.Owner.IsOrganization() {
		whitelistTeams, err = organization.GetTeamIDsByNames(ctx, repo.OwnerID, form.WhitelistTeams, false)
		if err != nil {
			if organization.IsErrTeamNotExist(err) {
				span.Outcome("refused_unknown_team")
				ctx.APIError(http.StatusUnprocessableEntity, err.Error())
				return
			}
			ctx.APIErrorInternal(err)
			return
		}
	}

	protectTag := &git_model.ProtectedTag{
		RepoID:           repo.ID,
		NamePattern:      strings.TrimSpace(namePattern),
		AllowlistUserIDs: whitelistUsers,
		AllowlistTeamIDs: whitelistTeams,
	}
	if err := git_model.InsertProtectedTag(ctx, protectTag); err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	audit.Record(ctx, audit_model.RepositoryTagProtectionAdd, repo, "pattern", protectTag.NamePattern)

	pt, err = git_model.GetProtectedTagByID(ctx, protectTag.ID)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	if pt == nil || pt.RepoID != repo.ID {
		ctx.APIErrorInternal(err)
		return
	}
	logProtectedTag(span, pt, "_after")

	ctx.JSON(http.StatusCreated, convert.ToTagProtection(ctx, pt, repo))
}

// EditTagProtection edits a tag protection for a repo
func EditTagProtection(ctx *context.APIContext) {
	// swagger:operation PATCH /repos/{owner}/{repo}/tag_protections/{id} repository repoEditTagProtection
	// ---
	// summary: Edit a tag protections for a repository. Only fields that are set will be changed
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
	//   description: id of protected tag
	//   type: integer
	//   required: true
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/EditTagProtectionOption"
	// responses:
	//   "200":
	//     "$ref": "#/responses/TagProtection"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "422":
	//     "$ref": "#/responses/validationError"
	//   "423":
	//     "$ref": "#/responses/repoArchivedError"
	span := utils.StartAPISpan(ctx, "api_repo_edit_tag_protection")
	defer span.End()

	repo := ctx.Repo.Repository
	form := web.GetForm[*api.EditTagProtectionOption](ctx)

	id := ctx.PathParamInt64("id")
	pt, err := git_model.GetProtectedTagByID(ctx, id)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	if pt == nil || pt.RepoID != repo.ID {
		ctx.APIErrorNotFound()
		return
	}
	logProtectedTag(span, pt, "_before")
	span.LogAPIAttrs(attribute.Bool("owner_is_org", repo.Owner.IsOrganization()), attribute.Int("repo_access_mode", int(ctx.Repo.Permission.AccessMode)))
	if form.NamePattern != nil {
		span.LogAPIAttrs(attribute.String("protected_tag_pattern_requested", *form.NamePattern))
	}
	if form.WhitelistUsernames != nil {
		span.LogAPIAttrs(attribute.Int("allowlist_users_requested", len(form.WhitelistUsernames)))
	}
	if form.WhitelistTeams != nil {
		span.LogAPIAttrs(attribute.Int("allowlist_teams_requested", len(form.WhitelistTeams)))
	}

	if form.NamePattern != nil {
		pt.NamePattern = *form.NamePattern
	}

	var whitelistUsers, whitelistTeams []int64
	if form.WhitelistTeams != nil {
		if repo.Owner.IsOrganization() {
			whitelistTeams, err = organization.GetTeamIDsByNames(ctx, repo.OwnerID, form.WhitelistTeams, false)
			if err != nil {
				if organization.IsErrTeamNotExist(err) {
					span.Outcome("refused_unknown_team")
					ctx.APIError(http.StatusUnprocessableEntity, err.Error())
					return
				}
				ctx.APIErrorInternal(err)
				return
			}
		}
		pt.AllowlistTeamIDs = whitelistTeams
	}

	if form.WhitelistUsernames != nil {
		whitelistUsers, err = user_model.GetUserIDsByNames(ctx, form.WhitelistUsernames, false)
		if err != nil {
			if user_model.IsErrUserNotExist(err) {
				span.Outcome("refused_unknown_user")
				ctx.APIError(http.StatusUnprocessableEntity, err.Error())
				return
			}
			ctx.APIErrorInternal(err)
			return
		}
		pt.AllowlistUserIDs = whitelistUsers
	}

	err = git_model.UpdateProtectedTag(ctx, pt)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	audit.Record(ctx, audit_model.RepositoryTagProtectionUpdate, repo, "pattern", pt.NamePattern)

	pt, err = git_model.GetProtectedTagByID(ctx, id)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	if pt == nil || pt.RepoID != repo.ID {
		ctx.APIErrorInternal(errors.New("new tag protection not found"))
		return
	}
	logProtectedTag(span, pt, "_after")

	ctx.JSON(http.StatusOK, convert.ToTagProtection(ctx, pt, repo))
}

// DeleteTagProtection
func DeleteTagProtection(ctx *context.APIContext) {
	// swagger:operation DELETE /repos/{owner}/{repo}/tag_protections/{id} repository repoDeleteTagProtection
	// ---
	// summary: Delete a specific tag protection for the repository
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
	//   description: id of protected tag
	//   type: integer
	//   required: true
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_repo_delete_tag_protection")
	defer span.End()

	repo := ctx.Repo.Repository
	id := ctx.PathParamInt64("id")
	pt, err := git_model.GetProtectedTagByID(ctx, id)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	if pt == nil || pt.RepoID != repo.ID {
		ctx.APIErrorNotFound()
		return
	}

	logProtectedTag(span, pt, "_before")
	span.LogAPIAttrs(attribute.Int("repo_access_mode", int(ctx.Repo.Permission.AccessMode)))
	err = git_model.DeleteProtectedTag(ctx, pt)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	audit.Record(ctx, audit_model.RepositoryTagProtectionRemove, repo, "pattern", pt.NamePattern)
	if left, err := git_model.GetProtectedTagByID(ctx, id); err != nil {
		span.Fail(err)
	} else {
		span.LogAPIAttrs(attribute.Bool("protected_tag_exists_after", left != nil))
	}

	ctx.Status(http.StatusNoContent)
}

func logProtectedTag(span *utils.APISpan, pt *git_model.ProtectedTag, suffix string) {
	span.LogAPIAttrs(attribute.Int64("protected_tag_id", pt.ID), attribute.Int64("protected_tag_repo_id"+suffix, pt.RepoID),
		attribute.String("protected_tag_pattern"+suffix, pt.NamePattern),
		attribute.Int64Slice("allowlist_user_ids"+suffix, pt.AllowlistUserIDs), attribute.Int64Slice("allowlist_team_ids"+suffix, pt.AllowlistTeamIDs))
}
