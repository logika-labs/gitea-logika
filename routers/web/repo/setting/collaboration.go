// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package setting

import (
	"errors"
	"net/http"
	"strings"

	"gitea.dev/models/organization"
	"gitea.dev/models/perm"
	"gitea.dev/models/perm/access"
	repo_model "gitea.dev/models/repo"
	unit_model "gitea.dev/models/unit"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/log"
	"gitea.dev/modules/setting"
	"gitea.dev/routers/web/repo/repotrace"
	"gitea.dev/services/context"
	"gitea.dev/services/mailer"
	repo_service "gitea.dev/services/repository"

	"go.opentelemetry.io/otel/attribute"
)

// Collaboration render a repository's collaboration page
func Collaboration(ctx *context.Context) {
	span := repotrace.StartPageView(ctx, "settings_collaboration")
	defer span.End()

	ctx.Data["Title"] = ctx.Tr("repo.settings.collaboration")
	ctx.Data["PageIsSettingsCollaboration"] = true

	users, _, err := repo_model.GetCollaborators(ctx, &repo_model.FindCollaborationOptions{RepoID: ctx.Repo.Repository.ID})
	if err != nil {
		ctx.ServerError("GetCollaborators", err)
		return
	}
	ctx.Data["Collaborators"] = users

	teams, err := organization.GetRepoTeams(ctx, ctx.Repo.Repository.OwnerID, ctx.Repo.Repository.ID)
	if err != nil {
		ctx.ServerError("GetRepoTeams", err)
		return
	}
	ctx.Data["Teams"] = teams
	ctx.Data["Repo"] = ctx.Repo.Repository
	ctx.Data["OrgID"] = ctx.Repo.Repository.OwnerID
	ctx.Data["OrgName"] = ctx.Repo.Repository.OwnerName
	ctx.Data["Org"] = ctx.Repo.Repository.Owner
	ctx.Data["Units"] = unit_model.Units
	ctx.Data["CanChangeRepoTeamAccess"] = access.CanDoerManageOrgRepoCollaboratorTeam(ctx, ctx.Repo.Repository, &ctx.Repo.Permission)
	ctx.HTML(http.StatusOK, tplCollaboration)
}

// CollaborationPost response for actions for a collaboration of a repository
func CollaborationPost(ctx *context.Context) {
	span := startCollaboratorWrite(ctx, "add")
	defer span.End()

	name := strings.ToLower(ctx.FormString("collaborator"))
	if len(name) == 0 || ctx.Repo.Owner.LowerName == name {
		span.Refuse("empty_or_owner", attribute.Int("collaborator_name_length", len(name)), attribute.Bool("collaborator_name_is_owner", ctx.Repo.Owner.LowerName == name))
		ctx.Redirect(setting.AppSubURL + ctx.Req.URL.EscapedPath())
		return
	}

	u, err := user_model.GetUserByName(ctx, name)
	if err != nil {
		if user_model.IsErrUserNotExist(err) {
			span.Refuse("user_not_found")
			ctx.Flash.Error(ctx.Tr("form.user_not_exist"))
			ctx.Redirect(setting.AppSubURL + ctx.Req.URL.EscapedPath())
		} else {
			ctx.ServerError("GetUserByName", err)
		}
		return
	}
	span.Span.SetAttributes(
		attribute.Int64("collaborator_id", u.ID),
		attribute.Bool("user_is_active", u.IsActive),
		attribute.Bool("collaborator_is_org", u.IsOrganization()),
		attribute.Int64("collaborator_mode_before", collaboratorMode(ctx, u.ID)),
		attribute.Int64("access_mode_requested", int64(perm.AccessModeWrite)),
	)

	if !u.IsActive {
		span.Refuse("inactive_user")
		ctx.Flash.Error(ctx.Tr("repo.settings.add_collaborator_inactive_user"))
		ctx.Redirect(setting.AppSubURL + ctx.Req.URL.EscapedPath())
		return
	}

	// Organization is not allowed to be added as a collaborator.
	if u.IsOrganization() {
		span.Refuse("organization")
		ctx.Flash.Error(ctx.Tr("repo.settings.org_not_allowed_to_be_collaborator"))
		ctx.Redirect(setting.AppSubURL + ctx.Req.URL.EscapedPath())
		return
	}

	if got, err := repo_model.IsCollaborator(ctx, ctx.Repo.Repository.ID, u.ID); err == nil && got {
		span.Refuse("already_collaborator")
		ctx.Flash.Error(ctx.Tr("repo.settings.add_collaborator_duplicate"))
		ctx.Redirect(ctx.Repo.RepoLink + "/settings/collaboration")
		return
	}

	// find the owner team of the organization the repo belongs too and
	// check if the user we're trying to add is an owner.
	if ctx.Repo.Repository.Owner.IsOrganization() {
		if isOwner, err := organization.IsOrganizationOwner(ctx, ctx.Repo.Repository.Owner.ID, u.ID); err != nil {
			ctx.ServerError("IsOrganizationOwner", err)
			return
		} else if isOwner {
			span.Refuse("org_owner", attribute.Bool("collaborator_is_org_owner", true))
			ctx.Flash.Error(ctx.Tr("repo.settings.add_collaborator_owner"))
			ctx.Redirect(setting.AppSubURL + ctx.Req.URL.EscapedPath())
			return
		}
		span.Span.SetAttributes(attribute.Bool("collaborator_is_org_owner", false))
	}

	if err = repo_service.AddOrUpdateCollaborator(ctx, ctx.Repo.Repository, u, perm.AccessModeWrite); err != nil {
		if errors.Is(err, user_model.ErrBlockedUser) {
			span.Refuse("blocked_user")
			ctx.Flash.Error(ctx.Tr("repo.settings.add_collaborator.blocked_user"))
			ctx.Redirect(ctx.Repo.RepoLink + "/settings/collaboration")
		} else {
			ctx.ServerError("AddOrUpdateCollaborator", err)
		}
		return
	}
	span.Span.SetAttributes(attribute.Int64("collaborator_mode_after", collaboratorMode(ctx, u.ID)))

	if setting.Service.EnableNotifyMail {
		mailer.SendCollaboratorMail(u, ctx.Doer, ctx.Repo.Repository)
	}

	ctx.Flash.Success(ctx.Tr("repo.settings.add_collaborator_success"))
	ctx.Redirect(setting.AppSubURL + ctx.Req.URL.EscapedPath())
}

// ChangeCollaborationAccessMode response for changing access of a collaboration
func ChangeCollaborationAccessMode(ctx *context.Context) {
	span := startCollaboratorWrite(ctx, "access_mode")
	defer span.End()

	// the frontend initRepoSettingsCollaboration logic: it only checks "resp.ok"
	u, err := user_model.GetUserByID(ctx, ctx.FormInt64("uid"))
	if err != nil {
		if user_model.IsErrUserNotExist(err) {
			span.Refuse("user_not_found")
		} else {
			span.Fail(err)
		}
		ctx.Status(http.StatusBadRequest)
		return
	}
	mode := perm.AccessMode(ctx.FormInt("mode"))
	span.Span.SetAttributes(
		attribute.Int64("collaborator_id", u.ID),
		attribute.Int64("access_mode_requested", int64(mode)),
		attribute.Int64("collaborator_mode_before", collaboratorMode(ctx, u.ID)),
	)
	if err := repo_service.AddOrUpdateCollaborator(ctx, ctx.Repo.Repository, u, mode); err != nil {
		if mode < perm.AccessModeRead || mode > perm.AccessModeAdmin {
			span.Refuse("invalid_mode")
		} else {
			span.Fail(err)
		}
		ctx.Status(http.StatusBadRequest)
		log.Error("AddOrUpdateCollaborator: %v", err)
		return
	}
	span.Span.SetAttributes(attribute.Int64("collaborator_mode_after", collaboratorMode(ctx, u.ID)))
	ctx.JSONOK()
}

// DeleteCollaboration delete a collaboration for a repository
func DeleteCollaboration(ctx *context.Context) {
	span := startCollaboratorWrite(ctx, "delete")
	defer span.End()

	if collaborator, err := user_model.GetUserByID(ctx, ctx.FormInt64("id")); err != nil {
		if user_model.IsErrUserNotExist(err) {
			span.Refuse("user_not_found")
			ctx.Flash.Error(ctx.Tr("form.user_not_exist"))
		} else {
			ctx.ServerError("GetUserByName", err)
			return
		}
	} else {
		span.Span.SetAttributes(
			attribute.Int64("collaborator_id", collaborator.ID),
			attribute.Int64("collaborator_mode_before", collaboratorMode(ctx, collaborator.ID)),
		)
		if err := repo_service.DeleteCollaboration(ctx, ctx.Repo.Repository, collaborator); err != nil {
			span.Fail(err)
			ctx.Flash.Error("DeleteCollaboration: " + err.Error())
		} else {
			ctx.Flash.Success(ctx.Tr("repo.settings.remove_collaborator_success"))
		}
		span.Span.SetAttributes(attribute.Int64("collaborator_mode_after", collaboratorMode(ctx, collaborator.ID)))
	}

	ctx.JSONRedirect(ctx.Repo.RepoLink + "/settings/collaboration")
}

// AddTeamPost response for adding a team to a repository
func AddTeamPost(ctx *context.Context) {
	span := startCollaboratorWrite(ctx, "team_add")
	defer span.End()

	if !canManageRepoCollaboratorTeam(ctx, span) {
		return
	}

	name := strings.ToLower(ctx.FormString("team"))
	if len(name) == 0 {
		span.Refuse("empty_name")
		ctx.Redirect(ctx.Repo.RepoLink + "/settings/collaboration")
		return
	}

	team, err := organization.OrgFromUser(ctx.Repo.Owner).GetTeam(ctx, name)
	if err != nil {
		if organization.IsErrTeamNotExist(err) {
			span.Refuse("team_not_found")
			ctx.Flash.Error(ctx.Tr("form.team_not_exist"))
			ctx.Redirect(ctx.Repo.RepoLink + "/settings/collaboration")
		} else {
			ctx.ServerError("GetTeam", err)
		}
		return
	}
	span.Span.SetAttributes(
		attribute.Int64("team_id", team.ID),
		attribute.Int64("team_org_id", team.OrgID),
	)

	if team.OrgID != ctx.Repo.Repository.OwnerID {
		span.Refuse("team_of_other_org")
		ctx.Flash.Error(ctx.Tr("repo.settings.team_not_in_organization"))
		ctx.Redirect(ctx.Repo.RepoLink + "/settings/collaboration")
		return
	}

	if organization.HasTeamRepo(ctx, ctx.Repo.Repository.OwnerID, team.ID, ctx.Repo.Repository.ID) {
		span.Refuse("already_linked", attribute.Bool("team_has_repo_before", true))
		ctx.Flash.Error(ctx.Tr("repo.settings.add_team_duplicate"))
		ctx.Redirect(ctx.Repo.RepoLink + "/settings/collaboration")
		return
	}
	span.Span.SetAttributes(attribute.Bool("team_has_repo_before", false))

	if err = repo_service.TeamAddRepository(ctx, team, ctx.Repo.Repository); err != nil {
		ctx.ServerError("TeamAddRepository", err)
		return
	}
	span.Span.SetAttributes(attribute.Bool("team_has_repo_after", organization.HasTeamRepo(ctx, team.OrgID, team.ID, ctx.Repo.Repository.ID)))

	ctx.Flash.Success(ctx.Tr("repo.settings.add_team_success"))
	ctx.Redirect(ctx.Repo.RepoLink + "/settings/collaboration")
}

// DeleteTeam response for deleting a team from a repository
func DeleteTeam(ctx *context.Context) {
	span := startCollaboratorWrite(ctx, "team_delete")
	defer span.End()

	if !canManageRepoCollaboratorTeam(ctx, span) {
		return
	}

	team, err := organization.GetTeamByID(ctx, ctx.FormInt64("id"))
	if err != nil {
		ctx.ServerError("GetTeamByID", err)
		return
	}
	span.Span.SetAttributes(
		attribute.Int64("team_id", team.ID),
		attribute.Int64("team_org_id", team.OrgID),
		attribute.Bool("team_has_repo_before", organization.HasTeamRepo(ctx, team.OrgID, team.ID, ctx.Repo.Repository.ID)),
	)

	if err = repo_service.RemoveRepositoryFromTeam(ctx, team, ctx.Repo.Repository.ID); err != nil {
		ctx.ServerError("team.RemoveRepositories", err)
		return
	}
	span.Span.SetAttributes(attribute.Bool("team_has_repo_after", organization.HasTeamRepo(ctx, team.OrgID, team.ID, ctx.Repo.Repository.ID)))

	ctx.Flash.Success(ctx.Tr("repo.settings.remove_team_success"))
	ctx.JSONRedirect(ctx.Repo.RepoLink + "/settings/collaboration")
}

func canManageRepoCollaboratorTeam(ctx *context.Context, span *repotrace.Handler) bool {
	canChange := access.CanDoerManageOrgRepoCollaboratorTeam(ctx, ctx.Repo.Repository, &ctx.Repo.Permission)
	if !canChange {
		span.Refuse("team_access_not_allowed")
		ctx.Flash.Error(ctx.Tr("repo.settings.change_team_access_not_allowed"))
		ctx.Redirect(ctx.Repo.RepoLink + "/settings/collaboration")
	}
	return canChange
}
