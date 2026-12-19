// Copyright 2017 Gitea. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"errors"
	"fmt"
	"net/http"

	"gitea.dev/models/db"
	git_model "gitea.dev/models/git"
	"gitea.dev/models/unit"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/util"
	"gitea.dev/modules/web"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/context"
	"gitea.dev/services/convert"
	commitstatus_service "gitea.dev/services/repository/commitstatus"

	"go.opentelemetry.io/otel/attribute"
)

// NewCommitStatus creates a new CommitStatus
func NewCommitStatus(ctx *context.APIContext) {
	// swagger:operation POST /repos/{owner}/{repo}/statuses/{sha} repository repoCreateStatus
	// ---
	// summary: Create a commit status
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
	//   description: sha of the commit
	//   type: string
	//   required: true
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/CreateStatusOption"
	// responses:
	//   "201":
	//     "$ref": "#/responses/CommitStatus"
	//   "400":
	//     "$ref": "#/responses/error"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_repo_new_commit_status")
	defer span.End()

	form := web.GetForm[*api.CreateStatusOption](ctx)
	sha := ctx.PathParam("sha")
	span.LogAPIAttrs(attribute.String("commit_sha_requested", sha), attribute.String("status_state", string(form.State)),
		attribute.String("status_context", form.Context), attribute.Int("code_access_mode", int(ctx.Repo.Permission.UnitAccessMode(unit.TypeCode))))
	if len(sha) == 0 {
		ctx.APIError(http.StatusBadRequest, "sha not provided")
		return
	}
	status := &git_model.CommitStatus{
		State:       form.State,
		TargetURL:   form.TargetURL,
		Description: form.Description,
		Context:     form.Context,
	}
	if err := commitstatus_service.CreateCommitStatus(ctx, ctx.Repo.Repository, ctx.Doer, sha, status); err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	if stored, has, err := db.GetByID[git_model.CommitStatus](ctx, status.ID); err != nil || !has {
		span.Fail(util.Iif(err != nil, err, errors.New("created commit status not found")))
	} else {
		span.LogAPIAttrs(attribute.String("commit_sha", stored.SHA), attribute.String("status_state_after", string(stored.State)),
			attribute.String("status_context_after", stored.Context), attribute.Int64("status_repo_id_after", stored.RepoID),
			attribute.Int64("status_creator_id_after", stored.CreatorID), attribute.Int64("status_index_after", stored.Index))
	}

	ctx.JSON(http.StatusCreated, convert.ToCommitStatus(ctx, status))
}

// GetCommitStatuses returns all statuses for any given commit hash
func GetCommitStatuses(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/statuses/{sha} repository repoListStatuses
	// ---
	// summary: Get a commit's statuses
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
	//   description: sha of the commit
	//   type: string
	//   required: true
	// - name: sort
	//   in: query
	//   description: type of sort
	//   type: string
	//   enum: [oldest, recentupdate, leastupdate, leastindex, highestindex]
	//   required: false
	// - name: state
	//   in: query
	//   description: type of state
	//   type: string
	//   enum: [pending, success, error, failure, warning]
	//   required: false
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
	//     "$ref": "#/responses/CommitStatusList"
	//   "400":
	//     "$ref": "#/responses/error"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_repo_list_commit_statuses", attribute.String("api_operation", "repo.GetCommitStatuses"))
	defer span.End()

	getCommitStatuses(ctx, ctx.PathParam("sha"))
}

// GetCommitStatusesByRef returns all statuses for any given commit ref
func GetCommitStatusesByRef(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/commits/{ref}/statuses repository repoListStatusesByRef
	// ---
	// summary: Get a commit's statuses, by branch/tag/commit reference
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
	// - name: ref
	//   in: path
	//   description: name of branch/tag/commit
	//   type: string
	//   required: true
	// - name: sort
	//   in: query
	//   description: type of sort
	//   type: string
	//   enum: [oldest, recentupdate, leastupdate, leastindex, highestindex]
	//   required: false
	// - name: state
	//   in: query
	//   description: type of state
	//   type: string
	//   enum: [pending, success, error, failure, warning]
	//   required: false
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
	//     "$ref": "#/responses/CommitStatusList"
	//   "400":
	//     "$ref": "#/responses/error"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_repo_list_commit_statuses", attribute.String("api_operation", "repo.GetCommitStatusesByRef"))
	defer span.End()

	refCommit := resolveRefCommit(ctx, ctx.PathParam("ref"), 7)
	if ctx.Written() {
		return
	}
	getCommitStatuses(ctx, refCommit.CommitID)
}

func getCommitStatuses(ctx *context.APIContext, commitID string) {
	repo := ctx.Repo.Repository

	listOptions := utils.GetListOptions(ctx)

	state := ctx.FormTrim("state")
	statuses, maxResults, err := db.FindAndCount[git_model.CommitStatus](ctx, &git_model.CommitStatusOptions{
		ListOptions: listOptions,
		RepoID:      repo.ID,
		SHA:         commitID,
		SortType:    ctx.FormTrim("sort"),
		State:       state,
	})
	if err != nil {
		ctx.APIErrorInternal(fmt.Errorf("GetCommitStatuses[%s, %s, %d]: %w", repo.FullName(), commitID, ctx.FormInt("page"), err))
		return
	}

	apiStatuses := make([]*api.CommitStatus, 0, len(statuses))
	var otherRepo, otherSHA, otherState int
	for _, status := range statuses {
		apiStatuses = append(apiStatuses, convert.ToCommitStatus(ctx, status))
		otherRepo += util.Iif(status.RepoID != repo.ID, 1, 0)
		otherSHA += util.Iif(status.SHA != commitID, 1, 0)
		otherState += util.Iif(state != "" && string(status.State) != state, 1, 0)
	}
	utils.CurrentAPISpan(ctx).LogAPIAttrs(attribute.String("commit_sha", commitID), attribute.String("status_filter_state", state),
		attribute.Int("list_page", listOptions.Page), attribute.Int("list_page_size", listOptions.PageSize),
		attribute.Int("list_items_returned", len(statuses)), attribute.Int64("list_total", maxResults),
		attribute.Int("statuses_other_repo_returned", otherRepo), attribute.Int("statuses_other_commit_returned", otherSHA),
		attribute.Int("statuses_other_state_returned", otherState))

	ctx.SetLinkHeader(maxResults, listOptions.PageSize)
	ctx.SetTotalCountHeader(maxResults)

	ctx.JSON(http.StatusOK, apiStatuses)
}

// GetCombinedCommitStatusByRef returns the combined status for any given commit hash
func GetCombinedCommitStatusByRef(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/commits/{ref}/status repository repoGetCombinedStatusByRef
	// ---
	// summary: Get a commit's combined status, by branch/tag/commit reference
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
	// - name: ref
	//   in: path
	//   description: name of branch/tag/commit
	//   type: string
	//   required: true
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
	//     "$ref": "#/responses/CombinedStatus"
	//   "400":
	//     "$ref": "#/responses/error"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_read", attribute.String("api_operation", "repo.GetCombinedCommitStatusByRef"))
	defer span.End()

	refCommit := resolveRefCommit(ctx, ctx.PathParam("ref"), 7)
	if ctx.Written() {
		return
	}

	repo := ctx.Repo.Repository
	listOptions := utils.GetListOptions(ctx)
	statuses, err := git_model.GetLatestCommitStatus(ctx, repo.ID, refCommit.Commit.ID.String(), listOptions)
	if err != nil {
		ctx.APIErrorInternal(fmt.Errorf("GetLatestCommitStatus[%s, %s]: %w", repo.FullName(), refCommit.CommitID, err))
		return
	}

	count, err := git_model.CountLatestCommitStatus(ctx, repo.ID, refCommit.Commit.ID.String())
	if err != nil {
		ctx.APIErrorInternal(fmt.Errorf("CountLatestCommitStatus[%s, %s]: %w", repo.FullName(), refCommit.CommitID, err))
		return
	}
	ctx.SetLinkHeader(count, listOptions.PageSize)
	ctx.SetTotalCountHeader(count)

	combiStatus := convert.ToCombinedStatus(ctx, refCommit.Commit.ID.String(), statuses,
		convert.ToRepo(ctx, repo, ctx.Repo.Permission))
	ctx.JSON(http.StatusOK, combiStatus)
}
