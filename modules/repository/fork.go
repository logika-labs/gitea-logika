// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repository

import (
	"context"

	"gitea.dev/models/organization"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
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
func CanUserForkRepo(ctx context.Context, user *user_model.User, repo *repo_model.Repository) (_ bool, err error) {
	ctx, span := tracer.Start(ctx, "repo_fork_check", trace.WithAttributes(
		attribute.Int64("repo_id", repo.ID),
		attribute.Int64("owner_id", repo.OwnerID),
		attribute.Bool("fork_into_same_owner_allowed", setting.Repository.AllowForkIntoSameOwner),
	))
	outcome := "refused_no_target"
	defer func() { endSpan(span, outcome, err) }()
	if user == nil {
		span.SetAttributes(attribute.Int64("actor_id", 0))
		outcome = "refused_anonymous"
		return false, nil
	}
	forkedByActor := repo_model.HasForkedRepo(ctx, user.ID, repo.ID)
	span.SetAttributes(attribute.Int64("actor_id", user.ID), attribute.Bool("fork_exists_for_actor", forkedByActor))
	if CanUserForkBetweenOwners(repo.OwnerID, user.ID) && !forkedByActor {
		outcome = "allowed_actor"
		return true, nil
	}
	ownedOrgs, err := organization.GetOrgsCanCreateRepoByUserID(ctx, user.ID)
	if err != nil {
		return false, err
	}
	span.SetAttributes(attribute.Int64("fork_target_orgs", int64(len(ownedOrgs))))
	for _, org := range ownedOrgs {
		if CanUserForkBetweenOwners(repo.OwnerID, org.ID) && !repo_model.HasForkedRepo(ctx, org.ID, repo.ID) {
			outcome = "allowed_org"
			return true, nil
		}
	}
	return false, nil
}
