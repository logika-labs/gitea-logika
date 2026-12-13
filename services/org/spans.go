// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package org

import (
	"context"
	"errors"

	"xorm.io/builder"

	"gitea.dev/models/db"
	org_model "gitea.dev/models/organization"
	packages_model "gitea.dev/models/packages"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/logika"
	"gitea.dev/modules/structs"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// finishSpan closes span with okOutcome, with specific when the caller names the refusal, with the generic refusal
// the error's kind gives, and otherwise fails it.
func finishSpan(span trace.Span, okOutcome, specific string, err error) {
	outcome := okOutcome
	if err != nil {
		switch {
		case specific != "":
			outcome = specific
		case errors.Is(err, util.ErrNotExist):
			outcome = "refused_not_found"
		case errors.Is(err, util.ErrAlreadyExist):
			outcome = "refused_exists"
		case errors.Is(err, util.ErrPermissionDenied):
			outcome = "refused_permission"
		case errors.Is(err, util.ErrInvalidArgument):
			outcome = "refused_invalid"
		default:
			outcome = "error"
			logika.Fail(span, err)
		}
	}
	span.SetAttributes(attribute.String("outcome", outcome))
	span.End()
}

// DeleteOrganization deletes an organization; purge also deletes its repositories.
func DeleteOrganization(ctx context.Context, org *org_model.Organization, purge bool) (err error) {
	ctx, span := logika.Tracer.Start(ctx, "org_delete", trace.WithAttributes(
		attribute.Int64("org_id", org.ID),
		attribute.Bool("org_delete_purge", purge),
	))
	defer func() {
		specific := ""
		switch {
		case repo_model.IsErrUserOwnRepos(err):
			specific = "refused_owns_repos"
		case packages_model.IsErrUserOwnPackages(err):
			specific = "refused_owns_packages"
		}
		if err == nil {
			rows, countErr := db.GetEngine(ctx).ID(org.ID).Count(new(user_model.User))
			if countErr == nil {
				span.SetAttributes(attribute.Int64("org_rows_after", rows))
			}
			repos, countErr := repo_model.CountRepositories(ctx, repo_model.CountRepositoryOptions{OwnerID: org.ID})
			if countErr == nil {
				span.SetAttributes(attribute.Int64("org_repos_after", repos))
			}
		}
		finishSpan(span, "deleted", specific, err)
	}()
	return deleteOrganizationAndData(ctx, org, purge)
}

// ChangeOrganizationVisibility sets an organization's visibility and makes its repositories follow it.
func ChangeOrganizationVisibility(ctx context.Context, org *org_model.Organization, visibility structs.VisibleType) (err error) {
	ctx, span := logika.Tracer.Start(ctx, "org_visibility_change", trace.WithAttributes(
		attribute.Int64("org_id", org.ID),
		attribute.String("org_visibility_before", org.Visibility.String()),
		attribute.String("org_visibility_requested", visibility.String()),
	))
	unchanged := org.Visibility == visibility
	defer func() {
		if err == nil && !unchanged && visibility == structs.VisibleTypePrivate {
			orgRepos := builder.In("repo_id", builder.Select("id").From("repository").Where(builder.Eq{"owner_id": org.ID}))
			if stars, countErr := db.GetEngine(ctx).Where(orgRepos).Count(new(repo_model.Star)); countErr == nil {
				span.SetAttributes(attribute.Int64("org_repo_stars_after", stars))
			}
			if watches, countErr := db.GetEngine(ctx).Where(orgRepos).Count(new(repo_model.Watch)); countErr == nil {
				span.SetAttributes(attribute.Int64("org_repo_watchers_after", watches))
			}
		}
		if err == nil && unchanged {
			span.SetAttributes(attribute.String("outcome", "unchanged"))
			span.End()
			return
		}
		finishSpan(span, "changed", "", err)
	}()
	return changeOrganizationVisibility(ctx, org, visibility)
}

// AddTeamMember adds user to team, and to its organization.
func AddTeamMember(ctx context.Context, team *org_model.Team, user *user_model.User) (err error) {
	ctx, span := logika.Tracer.Start(ctx, "org_team_member_add", trace.WithAttributes(
		attribute.Int64("org_id", team.OrgID),
		attribute.Int64("team_id", team.ID),
		attribute.Int64("subject_user_id", user.ID),
	))
	wasMember, _ := org_model.IsTeamMember(ctx, team.OrgID, team.ID, user.ID)
	span.SetAttributes(attribute.Bool("team_member_before", wasMember))
	defer func() {
		specific := ""
		if errors.Is(err, user_model.ErrBlockedUser) {
			specific = "refused_blocked"
		}
		if err == nil {
			isMember, _ := org_model.IsTeamMember(ctx, team.OrgID, team.ID, user.ID)
			inOrg, _ := org_model.IsOrganizationMember(ctx, team.OrgID, user.ID)
			span.SetAttributes(attribute.Bool("team_member_after", isMember), attribute.Bool("org_member_after", inOrg))
		}
		okOutcome := "added"
		if wasMember {
			okOutcome = "already_member"
		}
		finishSpan(span, okOutcome, specific, err)
	}()
	return addTeamMember(ctx, team, user)
}

// RemoveOrgUser removes user from the organization and its teams.
func RemoveOrgUser(ctx context.Context, org *org_model.Organization, user *user_model.User) (err error) {
	ctx, span := logika.Tracer.Start(ctx, "org_member_remove", trace.WithAttributes(
		attribute.Int64("org_id", org.ID),
		attribute.Int64("subject_user_id", user.ID),
	))
	wasMember, _ := org_model.IsOrganizationMember(ctx, org.ID, user.ID)
	span.SetAttributes(attribute.Bool("org_member_before", wasMember))
	defer func() {
		specific := ""
		if org_model.IsErrLastOrgOwner(err) {
			specific = "refused_last_owner"
		}
		if err == nil {
			isMember, _ := org_model.IsOrganizationMember(ctx, org.ID, user.ID)
			span.SetAttributes(attribute.Bool("org_member_after", isMember))
			if owners, ownersErr := org_model.GetOwnerTeam(ctx, org.ID); ownersErr == nil {
				span.SetAttributes(attribute.Int64("org_owners_after", int64(owners.NumMembers)))
			}
		}
		okOutcome := "removed"
		if !wasMember {
			okOutcome = "not_a_member"
		}
		finishSpan(span, okOutcome, specific, err)
	}()
	return removeOrgUser(ctx, org, user)
}
