// Copyright 2020 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"errors"
	"fmt"
	"net/http"

	"go.opentelemetry.io/otel/attribute"

	"gitea.dev/models/organization"
	"gitea.dev/models/perm"
	access_model "gitea.dev/models/perm/access"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/log"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/util"
	"gitea.dev/modules/web"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/context"
	"gitea.dev/services/convert"
	repo_service "gitea.dev/services/repository"
)

// Transfer transfers the ownership of a repository
func Transfer(ctx *context.APIContext) {
	// swagger:operation POST /repos/{owner}/{repo}/transfer repository repoTransfer
	// ---
	// summary: Transfer a repo ownership
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repo to transfer
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repo to transfer
	//   type: string
	//   required: true
	// - name: body
	//   in: body
	//   description: "Transfer Options"
	//   required: true
	//   schema:
	//     "$ref": "#/definitions/TransferRepoOption"
	// responses:
	//   "202":
	//     "$ref": "#/responses/Repository"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "422":
	//     "$ref": "#/responses/validationError"

	opts := web.GetForm[*api.TransferRepoOption](ctx)
	span := utils.StartAction(ctx, "api_repo_transfer", append(actor(ctx),
		attribute.Int64("repo_owner_before_user_id", ctx.Repo.Repository.OwnerID),
		attribute.Int("transfer_teams_requested", util.Iif(opts.TeamIDs != nil, len(*opts.TeamIDs), 0)))...)
	defer utils.EndAction(ctx, span)

	newOwner, err := user_model.GetUserByName(ctx, opts.NewOwner)
	if err != nil {
		if user_model.IsErrUserNotExist(err) {
			ctx.APIError(http.StatusNotFound, "The new owner does not exist or cannot be found")
			return
		}
		ctx.APIErrorInternal(err)
		return
	}

	span.SetAttributes(attribute.Int64("transfer_new_owner_user_id", newOwner.ID),
		attribute.Bool("transfer_new_owner_is_organization", newOwner.IsOrganization()),
		attribute.Bool("transfer_new_owner_is_private_org", newOwner.IsOrganization() && newOwner.Visibility == api.VisibleTypePrivate),
		attribute.Bool("doer_is_admin", ctx.Doer.IsAdmin))
	if newOwner.IsOrganization() {
		span.SetAttributes(attribute.Bool("doer_is_new_owner_org_member", organization.OrgFromUser(newOwner).HasMemberWithUserID(ctx, ctx.Doer.ID)))
	}
	if newOwner.Type == user_model.UserTypeOrganization {
		if !ctx.Doer.IsAdmin && newOwner.Visibility == api.VisibleTypePrivate && !organization.OrgFromUser(newOwner).HasMemberWithUserID(ctx, ctx.Doer.ID) {
			// The user shouldn't know about this organization
			ctx.APIError(http.StatusNotFound, "The new owner does not exist or cannot be found")
			return
		}
	}

	var teams []*organization.Team
	if opts.TeamIDs != nil {
		if !newOwner.IsOrganization() {
			ctx.APIError(http.StatusUnprocessableEntity, "Teams can only be added to organization-owned repositories")
			return
		}

		org := convert.ToOrganization(ctx, organization.OrgFromUser(newOwner))
		for _, tID := range *opts.TeamIDs {
			team, err := organization.GetTeamByID(ctx, tID)
			if err != nil {
				ctx.APIError(http.StatusUnprocessableEntity, fmt.Sprintf("team %d not found", tID))
				return
			}

			span.SetAttributes(attribute.Bool("transfer_team_foreign_found", team.OrgID != org.ID))
			if team.OrgID != org.ID {
				ctx.APIError(http.StatusForbidden, fmt.Sprintf("team %d belongs not to org %d", tID, org.ID))
				return
			}

			teams = append(teams, team)
		}
	}

	if ctx.Repo.GitRepo != nil {
		_ = ctx.Repo.GitRepo.Close()
		ctx.Repo.GitRepo = nil
	}

	oldFullname := ctx.Repo.Repository.FullName()

	if err := repo_service.StartRepositoryTransfer(ctx, ctx.Doer, newOwner, ctx.Repo.Repository, teams); err != nil {
		switch {
		case repo_model.IsErrRepoTransferInProgress(err):
			ctx.APIError(http.StatusConflict, err.Error())
		case repo_model.IsErrRepoAlreadyExist(err):
			ctx.APIError(http.StatusUnprocessableEntity, err.Error())
		case repo_service.IsRepositoryLimitReached(err):
			ctx.APIError(http.StatusForbidden, err.Error())
		case errors.Is(err, user_model.ErrBlockedUser):
			ctx.APIError(http.StatusForbidden, err.Error())
		default:
			ctx.APIErrorInternal(err)
		}
		return
	}

	span.SetAttributes(attribute.Int64("repo_owner_after_user_id", ctx.Repo.Repository.OwnerID),
		attribute.Bool("repo_transfer_pending", ctx.Repo.Repository.Status == repo_model.RepositoryPendingTransfer))
	if ctx.Repo.Repository.Status == repo_model.RepositoryPendingTransfer {
		log.Trace("Repository transfer initiated: %s -> %s", oldFullname, ctx.Repo.Repository.FullName())
		ctx.JSON(http.StatusCreated, convert.ToRepo(ctx, ctx.Repo.Repository, access_model.Permission{AccessMode: perm.AccessModeAdmin}))
		return
	}

	log.Trace("Repository transferred: %s -> %s", oldFullname, ctx.Repo.Repository.FullName())
	ctx.JSON(http.StatusAccepted, convert.ToRepo(ctx, ctx.Repo.Repository, access_model.Permission{AccessMode: perm.AccessModeAdmin}))
}

// AcceptTransfer accept a repo transfer
func AcceptTransfer(ctx *context.APIContext) {
	// swagger:operation POST /repos/{owner}/{repo}/transfer/accept repository acceptRepoTransfer
	// ---
	// summary: Accept a repo transfer
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repo to transfer
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repo to transfer
	//   type: string
	//   required: true
	// responses:
	//   "202":
	//     "$ref": "#/responses/Repository"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"

	span := utils.StartAction(ctx, "api_repo_transfer_answer", append(actor(ctx),
		attribute.String("repo_transfer_answer", "accept"),
		attribute.Int64("repo_owner_before_user_id", ctx.Repo.Repository.OwnerID))...)
	defer utils.EndAction(ctx, span)
	err := repo_service.AcceptTransferOwnership(ctx, ctx.Repo.Repository, ctx.Doer)
	if err != nil {
		switch {
		case repo_model.IsErrNoPendingTransfer(err):
			ctx.APIError(http.StatusNotFound, err.Error())
		case errors.Is(err, util.ErrPermissionDenied):
			ctx.APIError(http.StatusForbidden, err.Error())
		case repo_service.IsRepositoryLimitReached(err):
			ctx.APIError(http.StatusForbidden, err.Error())
		default:
			ctx.APIErrorInternal(err)
		}
		return
	}

	span.SetAttributes(attribute.Int64("repo_owner_after_user_id", ctx.Repo.Repository.OwnerID))
	ctx.JSON(http.StatusAccepted, convert.ToRepo(ctx, ctx.Repo.Repository, ctx.Repo.Permission))
}

// RejectTransfer reject a repo transfer
func RejectTransfer(ctx *context.APIContext) {
	// swagger:operation POST /repos/{owner}/{repo}/transfer/reject repository rejectRepoTransfer
	// ---
	// summary: Reject a repo transfer
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repo to transfer
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repo to transfer
	//   type: string
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/Repository"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"

	span := utils.StartAction(ctx, "api_repo_transfer_answer", append(actor(ctx),
		attribute.String("repo_transfer_answer", "reject"),
		attribute.Int64("repo_owner_before_user_id", ctx.Repo.Repository.OwnerID))...)
	defer utils.EndAction(ctx, span)
	err := repo_service.RejectRepositoryTransfer(ctx, ctx.Repo.Repository, ctx.Doer)
	if err != nil {
		switch {
		case repo_model.IsErrNoPendingTransfer(err):
			ctx.APIError(http.StatusNotFound, err.Error())
		case errors.Is(err, util.ErrPermissionDenied):
			ctx.APIError(http.StatusForbidden, err.Error())
		default:
			ctx.APIErrorInternal(err)
		}
		return
	}

	span.SetAttributes(attribute.Int64("repo_owner_after_user_id", ctx.Repo.Repository.OwnerID))
	ctx.JSON(http.StatusOK, convert.ToRepo(ctx, ctx.Repo.Repository, ctx.Repo.Permission))
}
