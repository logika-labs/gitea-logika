// Copyright 2014 The Gogs Authors. All rights reserved.
// Copyright 2020 The Gitea Authors.
// SPDX-License-Identifier: MIT

package context

import (
	"strings"

	"gitea.dev/models/organization"
	"gitea.dev/models/perm"
	"gitea.dev/models/unit"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/markup"
	"gitea.dev/modules/markup/markdown"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/structs"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// Organization contains organization context
type Organization struct {
	IsOwner      bool
	IsMember     bool
	IsTeamMember bool // Is member of team.

	Organization     *organization.Organization
	OrgLink          string
	CanCreateOrgRepo bool

	Team  *organization.Team
	Teams []*organization.Team
}

func (org *Organization) CanWriteAnyRepoUnit(ctx *Context, unitType unit.Type) bool {
	return org.Organization.AnyRepoUnitPermission(ctx, ctx.Doer, unitType) >= perm.AccessModeWrite
}

func (org *Organization) CanReadAnyRepoUnit(ctx *Context, unitType unit.Type) bool {
	return org.Organization.AnyRepoUnitPermission(ctx, ctx.Doer, unitType) >= perm.AccessModeRead
}

func GetOrganizationByParams(ctx *Context) {
	orgName := ctx.PathParam("org")

	var err error

	ctx.Org.Organization, err = organization.GetOrgByName(ctx, orgName)
	if err != nil {
		if organization.IsErrOrgNotExist(err) {
			redirectUserID, err := user_model.LookupUserRedirect(ctx, orgName)
			if err == nil {
				RedirectToUser(ctx.Base, ctx.Doer, orgName, redirectUserID)
			} else if user_model.IsErrUserRedirectNotExist(err) {
				ctx.NotFound(err)
			} else {
				ctx.ServerError("LookupUserRedirect", err)
			}
		} else {
			ctx.ServerError("GetUserByName", err)
		}
		return
	}
}

type OrgAssignmentOptions struct {
	RequireMember     bool
	RequireOwner      bool
	RequireTeamMember bool
}

// OrgAssignment returns a middleware to handle organization assignment
func OrgAssignment(orgAssignmentOpts OrgAssignmentOptions) func(ctx *Context) {
	return func(ctx *Context) {
		opts := orgAssignmentOpts // it must be a copy, because the values will be changed
		_, span := tracer.Start(ctx, "org_assignment", trace.WithAttributes(append(actorAttrs(ctx.Doer),
			attribute.Bool("require_member", opts.RequireMember),
			attribute.Bool("require_owner", opts.RequireOwner),
			attribute.Bool("require_team_member", opts.RequireTeamMember),
		)...))
		outcome := "assigned"
		defer func() {
			if ctx.Written() && outcome == "assigned" {
				outcome = "responded"
			}
			endSpanByStatus(span, ctx.Base, outcome)
		}()
		var err error
		if ctx.ContextUser == nil {
			// if Organization is not defined, get it from params
			if ctx.Org.Organization == nil {
				GetOrganizationByParams(ctx)
				if ctx.Written() {
					outcome = "not_found_org"
					return
				}
			}
		} else if ctx.ContextUser.IsOrganization() {
			ctx.Org.Organization = (*organization.Organization)(ctx.ContextUser)
		} else {
			// ContextUser is an individual User
			outcome = "skipped_individual"
			return
		}

		org := ctx.Org.Organization
		span.SetAttributes(
			attribute.Int64("org_id", org.ID),
			attribute.String("org_visibility", org.Visibility.String()),
		)

		// Handle Visibility
		if org.Visibility != structs.VisibleTypePublic && !ctx.IsSigned {
			// We must be signed in to see limited or private organizations
			outcome = "refused_not_signed_in"
			ctx.NotFound(err)
			return
		}

		if org.Visibility == structs.VisibleTypePrivate {
			opts.RequireMember = true
		} else if ctx.IsSigned && ctx.Doer.IsRestricted {
			opts.RequireMember = true
		}

		ctx.ContextUser = org.AsUser()
		ctx.Data["Org"] = org

		// Admin has super access.
		if ctx.IsSigned && ctx.Doer.IsAdmin {
			ctx.Org.IsOwner = true
			ctx.Org.IsMember = true
			ctx.Org.IsTeamMember = true
			ctx.Org.CanCreateOrgRepo = true
		} else if ctx.IsSigned {
			ctx.Org.IsOwner, err = org.IsOwnedBy(ctx, ctx.Doer.ID)
			if err != nil {
				ctx.ServerError("IsOwnedBy", err)
				return
			}
			span.SetAttributes(attribute.Bool("org_owner_found", ctx.Org.IsOwner))

			if ctx.Org.IsOwner {
				ctx.Org.IsMember = true
				ctx.Org.IsTeamMember = true
				ctx.Org.CanCreateOrgRepo = true
			} else {
				ctx.Org.IsMember, err = org.IsOrgMember(ctx, ctx.Doer.ID)
				if err != nil {
					ctx.ServerError("IsOrgMember", err)
					return
				}
				span.SetAttributes(attribute.Bool("org_member_found", ctx.Org.IsMember))
				if ctx.Org.IsMember {
					ctx.Org.CanCreateOrgRepo, err = org.CanCreateOrgRepo(ctx, ctx.Doer.ID)
					if err != nil {
						ctx.ServerError("CanCreateOrgRepo", err)
						return
					}
				}
			}
		} else {
			// Fake data.
			ctx.Data["SignedUser"] = &user_model.User{}
		}
		span.SetAttributes(attribute.Bool("require_member_effective", opts.RequireMember))
		if (opts.RequireMember && !ctx.Org.IsMember) || (opts.RequireOwner && !ctx.Org.IsOwner) {
			outcome = util.Iif(opts.RequireMember && !ctx.Org.IsMember, "refused_not_member", "refused_not_owner")
			ctx.NotFound(err)
			return
		}
		ctx.Data["IsOrganizationOwner"] = ctx.Org.IsOwner
		ctx.Data["IsOrganizationMember"] = ctx.Org.IsMember
		ctx.Data["IsPackageEnabled"] = setting.Packages.Enabled
		ctx.Data["IsRepoIndexerEnabled"] = setting.Indexer.RepoIndexerEnabled
		ctx.Data["IsPublicMember"] = func(uid int64) bool {
			is, _ := organization.IsPublicMembership(ctx, ctx.Org.Organization.ID, uid)
			return is
		}
		ctx.Data["CanCreateOrgRepo"] = ctx.Org.CanCreateOrgRepo

		ctx.Org.OrgLink = org.AsUser().OrganisationLink()
		ctx.Data["OrgLink"] = ctx.Org.OrgLink

		// Member
		findMembersOpts := &organization.FindOrgMembersOpts{
			Doer:         ctx.Doer,
			OrgID:        org.ID,
			IsDoerMember: ctx.Org.IsMember,
		}
		ctx.Data["NumMembers"], err = organization.CountOrgMembers(ctx, findMembersOpts)
		if err != nil {
			ctx.ServerError("CountOrgMembers", err)
			return
		}

		// Team.
		shouldSeeAllTeams, err := UserShouldSeeAllOrgTeams(ctx)
		if err != nil {
			ctx.ServerError("UserShouldSeeAllOrgTeams", err)
			return
		}
		switch {
		case shouldSeeAllTeams:
			ctx.Org.Teams, err = org.LoadTeams(ctx)
			if err != nil {
				ctx.ServerError("LoadTeams", err)
				return
			}
		case ctx.IsSigned:
			// Signed-in non-members still see teams whose visibility tier
			// includes them (public for any signed-in user, plus limited
			// for org members), and any team they directly belong to.
			ctx.Org.Teams, _, err = organization.SearchTeam(ctx, &organization.SearchTeamOptions{
				OrgID:               org.ID,
				UserID:              ctx.Doer.ID,
				IncludeVisibilities: organization.VisibleTeamVisibilitiesFor(ctx.Org.IsMember, true),
			})
			if err != nil {
				ctx.ServerError("SearchTeam", err)
				return
			}
		}
		if ctx.Org.IsMember {
			ctx.Data["NumTeams"] = len(ctx.Org.Teams)
		}

		teamName := ctx.PathParam("team")
		if len(teamName) > 0 {
			teamExists := false
			for _, team := range ctx.Org.Teams {
				if strings.EqualFold(team.LowerName, teamName) {
					teamExists = true
					ctx.Org.Team = team
					ctx.Data["Team"] = ctx.Org.Team
					break
				}
			}

			if !teamExists {
				outcome = "not_found_team"
				ctx.NotFound(err)
				return
			}
			span.SetAttributes(attribute.Int64("team_id", ctx.Org.Team.ID))

			// Membership in a visible team is not implied by its presence in
			// ctx.Org.Teams; admins/org owners keep the privileged flag set
			// earlier in this function.
			if !ctx.Org.IsOwner {
				ctx.Org.IsTeamMember, err = organization.IsTeamMember(ctx, org.ID, ctx.Org.Team.ID, ctx.Doer.ID)
				if err != nil {
					ctx.ServerError("IsTeamMember", err)
					return
				}
				span.SetAttributes(attribute.Bool("team_member_found", ctx.Org.IsTeamMember))
			}
			ctx.Data["IsTeamMember"] = ctx.Org.IsTeamMember
			if opts.RequireTeamMember && !ctx.Org.IsTeamMember {
				outcome = "refused_not_team_member"
				ctx.NotFound(err)
				return
			}
		}
		ctx.Data["ContextUser"] = ctx.ContextUser

		ctx.Data["CanReadProjects"] = ctx.Org.CanReadAnyRepoUnit(ctx, unit.TypeProjects)
		ctx.Data["CanReadPackages"] = ctx.Org.CanReadAnyRepoUnit(ctx, unit.TypePackages)
		ctx.Data["CanReadCode"] = ctx.Org.CanReadAnyRepoUnit(ctx, unit.TypeCode)

		ctx.Data["IsFollowing"] = ctx.Doer != nil && user_model.IsFollowing(ctx, ctx.Doer.ID, ctx.ContextUser.ID)
		if len(ctx.ContextUser.Description) != 0 {
			content, err := markdown.RenderString(markup.NewRenderContext(ctx), ctx.ContextUser.Description)
			if err != nil {
				ctx.ServerError("RenderString", err)
				return
			}
			ctx.Data["RenderedDescription"] = content
		}
	}
}

// UserShouldSeeAllOrgTeams tells if a user has permission to view all teams in the org.
func UserShouldSeeAllOrgTeams(ctx *Context) (all bool, err error) {
	_, span := tracer.Start(ctx, "org_teams_visibility", trace.WithAttributes(append(actorAttrs(ctx.Doer),
		attribute.Int64("org_id", ctx.Org.Organization.ID),
		attribute.Bool("org_member_found", ctx.Org.IsMember),
		attribute.Bool("org_owner_found", ctx.Org.IsOwner),
	)...))
	defer func() {
		span.SetAttributes(attribute.String("outcome", util.Iif(err != nil, "failed", util.Iif(all, "all_teams", "visible_teams_only"))))
		endSpan(span, err)
	}()
	if !ctx.Org.IsMember {
		return false, nil
	}

	if ctx.Org.IsOwner {
		return true, nil
	}

	teams, err := ctx.Org.Organization.GetUserTeams(ctx, ctx.Doer.ID)
	if err != nil {
		return false, err
	}
	var maxMode, allReposMaxMode perm.AccessMode
	for _, t := range teams {
		maxMode = max(maxMode, t.AccessMode)
		if t.IncludesAllRepositories {
			allReposMaxMode = max(allReposMaxMode, t.AccessMode)
		}
	}
	span.SetAttributes(
		attribute.Int64("actor_org_team_max_access_mode", int64(maxMode)),
		attribute.Int64("actor_org_all_repos_team_max_access_mode", int64(allReposMaxMode)),
	)
	return teams.HasAllRepoAdminAccess(), nil
}
