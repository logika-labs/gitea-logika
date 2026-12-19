// Copyright 2014 The Gogs Authors. All rights reserved.
// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package org

import (
	"context"
	"fmt"

	audit_model "gitea.dev/models/audit"
	"gitea.dev/models/db"
	"gitea.dev/models/organization"
	access_model "gitea.dev/models/perm/access"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/services/audit"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// RemoveOrgUser removes user from given organization.
func RemoveOrgUser(ctx context.Context, org *organization.Organization, user *user_model.User) (err error) {
	ou := new(organization.OrgUser)
	ctx, span := tracer.Start(ctx, "org_user_remove", trace.WithAttributes(
		attribute.Int64("org_id", org.ID),
		attribute.Int64("user_id", user.ID),
	))
	outcome := "failed"
	defer func() {
		if outcome == "removed" {
			inOrg, _ := db.GetEngine(ctx).Where("org_id = ? AND uid = ?", org.ID, user.ID).Exist(new(organization.OrgUser))
			teamsLeft, _ := db.GetEngine(ctx).Where("org_id = ? AND uid = ?", org.ID, user.ID).Count(new(organization.TeamUser))
			attrs := []attribute.KeyValue{attribute.Bool("org_member_after", inOrg), attribute.Int64("team_memberships_left", teamsLeft)}
			if owners, err := ownerTeamMembers(ctx, org.ID); err == nil {
				attrs = append(attrs, attribute.Int64("owner_team_members_after", owners))
			}
			span.SetAttributes(attrs...)
		}
		endOutcomeSpan(span, outcome, err)
	}()

	has, err := db.GetEngine(ctx).
		Where("uid=?", user.ID).
		And("org_id=?", org.ID).
		Get(ou)
	if err != nil {
		return fmt.Errorf("get org-user: %w", err)
	} else if !has {
		outcome = "skipped_not_member"
		return nil
	}

	// Check if the user to delete is the last member in owner team.
	if isOwner, err := organization.IsOrganizationOwner(ctx, org.ID, user.ID); err != nil {
		return err
	} else if isOwner {
		t, err := organization.GetOwnerTeam(ctx, org.ID)
		if err != nil {
			return err
		}
		span.SetAttributes(attribute.Bool("user_is_org_owner", true), attribute.Int64("owner_team_num_members_before", int64(t.NumMembers)))
		if t.NumMembers == 1 {
			if err := t.LoadMembers(ctx); err != nil {
				return err
			}
			if t.Members[0].ID == user.ID {
				outcome = "refused_last_owner"
				return organization.ErrLastOrgOwner{UID: user.ID}
			}
		}
	}

	if err := db.WithTx(ctx, func(ctx context.Context) error {
		if _, err := db.DeleteByID[organization.OrgUser](ctx, ou.ID); err != nil {
			return err
		} else if _, err = db.Exec(ctx, "UPDATE `user` SET num_members=num_members-1 WHERE id=?", org.ID); err != nil {
			return err
		}

		// Delete all repository accesses and unwatch them.
		env, err := repo_model.AccessibleReposEnv(ctx, org, user.ID)
		if err != nil {
			return fmt.Errorf("AccessibleReposEnv: %w", err)
		}
		repoIDs, err := env.RepoIDs(ctx)
		if err != nil {
			return fmt.Errorf("GetUserRepositories [%d]: %w", user.ID, err)
		}

		for _, repoID := range repoIDs {
			repo, err := repo_model.GetRepositoryByID(ctx, repoID)
			if err != nil {
				return err
			}
			if err = repo_model.WatchRepoAuto(ctx, user, repo, false); err != nil {
				return err
			}
		}

		if len(repoIDs) > 0 {
			if _, err = db.GetEngine(ctx).
				Where("user_id = ?", user.ID).
				In("repo_id", repoIDs).
				Delete(new(access_model.Access)); err != nil {
				return err
			}
		}

		// Delete member in their teams.
		teams, err := organization.GetUserOrgTeams(ctx, org.ID, user.ID)
		if err != nil {
			return err
		}
		for _, t := range teams {
			if err = removeTeamMember(ctx, t, user); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}

	audit.Record(ctx, audit_model.OrganizationMemberRemove, audit.ScopeFromUserID(ctx, org.ID), "member", user.Name)
	outcome = "removed"
	return nil
}
