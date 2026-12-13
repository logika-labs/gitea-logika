// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repository

import (
	"context"

	"gitea.dev/models/organization"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/logika"
	"gitea.dev/modules/setting"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// CanUserForkBetweenOwners returns true if user can fork between owners.
// By default, a user can fork a repository from another owner, but not from themselves.
// Many users really like to fork their own repositories, so add an experimental setting to allow this.
func CanUserForkBetweenOwners(id1, id2 int64) bool {
	if id1 != id2 {
		return true
	}
	return setting.Repository.AllowForkIntoSameOwner
}

// CanUserForkRepo returns true if specified user can fork repository.
func CanUserForkRepo(ctx context.Context, user *user_model.User, repo *repo_model.Repository) (allowed bool, err error) {
	_, span := logika.Tracer.Start(ctx, "fork_permission_decide", trace.WithAttributes(
		attribute.Int64("repo_id", repo.ID), attribute.Int64("repo_owner_id", repo.OwnerID),
		attribute.Bool("fork_allow_same_owner", setting.Repository.AllowForkIntoSameOwner)))
	defer span.End()
	outcome, userForked, orgsChecked := "refused_anonymous", false, 0
	defer func() {
		span.SetAttributes(attribute.String("fork_decision", outcome), attribute.Bool("fork_user_already_forked", userForked),
			attribute.Int64("fork_orgs_checked", int64(orgsChecked)))
		logika.Fail(span, err)
	}()
	if user == nil {
		return false, nil
	}
	span.SetAttributes(attribute.Int64("user_id", user.ID))
	userForked = repo_model.HasForkedRepo(ctx, user.ID, repo.ID)
	outcome = "refused_no_target"
	if CanUserForkBetweenOwners(repo.OwnerID, user.ID) && !userForked {
		outcome = "allowed_self"
		return true, nil
	}
	ownedOrgs, err := organization.GetOrgsCanCreateRepoByUserID(ctx, user.ID)
	if err != nil {
		outcome = "failed_org_lookup"
		return false, err
	}
	for _, org := range ownedOrgs {
		orgsChecked++
		if CanUserForkBetweenOwners(repo.OwnerID, org.ID) && !repo_model.HasForkedRepo(ctx, org.ID, repo.ID) {
			outcome = "allowed_org"
			return true, nil
		}
	}
	return false, nil
}
