// Copyright 2020 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"errors"
	"fmt"
	"net/http"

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

	"go.opentelemetry.io/otel/attribute"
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
	span := utils.StartAPISpan(ctx, "api_repo_transfer")
	defer span.End()

	opts := web.GetForm[*api.TransferRepoOption](ctx)

	newOwner, err := user_model.GetUserByName(ctx, opts.NewOwner)
	if err != nil {
		if user_model.IsErrUserNotExist(err) {
			ctx.APIError(http.StatusNotFound, "The new owner does not exist or cannot be found")
			return
		}
		ctx.APIErrorInternal(err)
		return
	}

	span.LogAPIAttrs(attribute.Int64("new_owner_id", newOwner.ID), attribute.Bool("owner_is_org", newOwner.IsOrganization()),
		attribute.String("new_owner_visibility", newOwner.Visibility.String()), attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin))
	if newOwner.Type == user_model.UserTypeOrganization {
		if !ctx.Doer.IsAdmin && newOwner.Visibility == api.VisibleTypePrivate {
			isMember := organization.OrgFromUser(newOwner).HasMemberWithUserID(ctx, ctx.Doer.ID)
			span.LogAPIAttrs(attribute.Bool("actor_is_org_member", isMember))
			if !isMember {
				// The user shouldn't know about this organization
				span.Outcome("refused_owner_not_found")
				ctx.APIError(http.StatusNotFound, "The new owner does not exist or cannot be found")
				return
			}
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

			if team.OrgID != org.ID {
				span.Outcome("refused_team_of_other_org")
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

	span.LogAPIAttrs(attribute.Int64("repo_owner_id_after", ctx.Repo.Repository.OwnerID))
	if ctx.Repo.Repository.Status == repo_model.RepositoryPendingTransfer {
		span.Outcome("pending")
		log.Trace("Repository transfer initiated: %s -> %s", oldFullname, ctx.Repo.Repository.FullName())
		ctx.JSON(http.StatusCreated, convert.ToRepo(ctx, ctx.Repo.Repository, access_model.Permission{AccessMode: perm.AccessModeAdmin}))
		return
	}

	span.Outcome("transferred")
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
	span := utils.StartAPISpan(ctx, "api_repo_accept_transfer")
	defer span.End()

	logPendingTransfer(ctx, span)
	err := repo_service.AcceptTransferOwnership(ctx, ctx.Repo.Repository, ctx.Doer)
	if err != nil {
		switch {
		case repo_model.IsErrNoPendingTransfer(err):
			span.Outcome("refused_no_pending_transfer")
			ctx.APIError(http.StatusNotFound, err.Error())
		case errors.Is(err, util.ErrPermissionDenied):
			span.Outcome("refused_not_recipient")
			ctx.APIError(http.StatusForbidden, err.Error())
		case repo_service.IsRepositoryLimitReached(err):
			ctx.APIError(http.StatusForbidden, err.Error())
		default:
			ctx.APIErrorInternal(err)
		}
		return
	}
	if repo, err := repo_model.GetRepositoryByID(ctx, ctx.Repo.Repository.ID); err != nil {
		span.Fail(err)
	} else {
		span.LogAPIAttrs(attribute.Int64("repo_owner_id_after", repo.OwnerID), attribute.Int("repo_status_after", int(repo.Status)))
	}
	logPendingTransfersAfter(ctx, span)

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
	span := utils.StartAPISpan(ctx, "api_repo_reject_transfer")
	defer span.End()

	logPendingTransfer(ctx, span)
	err := repo_service.RejectRepositoryTransfer(ctx, ctx.Repo.Repository, ctx.Doer)
	if err != nil {
		switch {
		case repo_model.IsErrNoPendingTransfer(err):
			span.Outcome("refused_no_pending_transfer")
			ctx.APIError(http.StatusNotFound, err.Error())
		case errors.Is(err, util.ErrPermissionDenied):
			span.Outcome("refused_not_recipient")
			ctx.APIError(http.StatusForbidden, err.Error())
		default:
			ctx.APIErrorInternal(err)
		}
		return
	}
	if repo, err := repo_model.GetRepositoryByID(ctx, ctx.Repo.Repository.ID); err != nil {
		span.Fail(err)
	} else {
		span.LogAPIAttrs(attribute.Int64("repo_owner_id_after", repo.OwnerID), attribute.Int("repo_status_after", int(repo.Status)))
	}
	logPendingTransfersAfter(ctx, span)

	ctx.JSON(http.StatusOK, convert.ToRepo(ctx, ctx.Repo.Repository, ctx.Repo.Permission))
}

func logPendingTransfer(ctx *context.APIContext, span *utils.APISpan) {
	span.LogAPIAttrs(attribute.Int("repo_status_before", int(ctx.Repo.Repository.Status)))
	transfer, err := repo_model.GetPendingRepositoryTransfer(ctx, ctx.Repo.Repository)
	if err != nil {
		if !repo_model.IsErrNoPendingTransfer(err) {
			span.Fail(err)
		}
		span.LogAPIAttrs(attribute.Bool("transfer_pending_found", false))
		return
	}
	span.LogAPIAttrs(attribute.Bool("transfer_pending_found", true), attribute.Int64("recipient_id", transfer.RecipientID))
	if recipient, err := user_model.GetUserByID(ctx, transfer.RecipientID); err != nil {
		span.Fail(err)
	} else if recipient.IsOrganization() {
		isOwner, err := organization.OrgFromUser(recipient).IsOwnedBy(ctx, ctx.Doer.ID)
		if err != nil {
			span.Fail(err)
		}
		span.LogAPIAttrs(attribute.Bool("recipient_is_org", true), attribute.Bool("actor_is_org_owner", isOwner))
	} else {
		span.LogAPIAttrs(attribute.Bool("recipient_is_org", false))
	}
}

func logPendingTransfersAfter(ctx *context.APIContext, span *utils.APISpan) {
	exists, err := repo_model.IsRepositoryTransferExist(ctx, ctx.Repo.Repository.ID)
	if err != nil {
		span.Fail(err)
		return
	}
	span.LogAPIAttrs(attribute.Bool("transfer_pending_after", exists))
}
