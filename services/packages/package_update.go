// Copyright 2025 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package packages

import (
	"context"
	"errors"
	"fmt"

	org_model "gitea.dev/models/organization"
	packages_model "gitea.dev/models/packages"
	"gitea.dev/models/perm"
	access_model "gitea.dev/models/perm/access"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unit"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

func startLinkChange(ctx context.Context, op string, pkg *packages_model.Package, doer *user_model.User) (context.Context, trace.Span) {
	return tracer.Start(ctx, "package_link_change", trace.WithAttributes(
		attribute.String("package_link_op", op),
		attribute.Int64("package_id", pkg.ID),
		attribute.Int64("package_owner_id", pkg.OwnerID),
		attribute.Int64("package_repo_id_before", pkg.RepoID),
		attribute.Int64("actor_id", userID(doer)),
	))
}

func linkOutcome(err error) (string, error) {
	switch {
	case err == nil:
		return "done", nil
	case errors.Is(err, util.ErrPermissionDenied):
		return "refused_forbidden", nil
	case errors.Is(err, util.ErrInvalidArgument):
		return "refused_invalid", nil
	}
	return "failed", err
}

func LinkToRepository(ctx context.Context, pkg *packages_model.Package, repo *repo_model.Repository, doer *user_model.User) (err error) {
	ctx, span := startLinkChange(ctx, "link", pkg, doer)
	span.SetAttributes(attribute.Int64("repo_id", repo.ID), attribute.Int64("repo_owner_id", repo.OwnerID))
	defer func() {
		outcome, failErr := linkOutcome(err)
		finishSpan(span, failErr, outcome)
	}()

	if pkg.OwnerID != repo.OwnerID {
		return util.ErrPermissionDenied
	}
	if pkg.RepoID > 0 {
		return util.ErrInvalidArgument
	}

	perms, err := access_model.GetDoerRepoPermission(ctx, repo, doer)
	if err != nil {
		return fmt.Errorf("error getting permissions for user %d on repository %d: %w", doer.ID, repo.ID, err)
	}
	span.SetAttributes(attribute.Bool("doer_can_write_packages", perms.CanWrite(unit.TypePackages)))
	if !perms.CanWrite(unit.TypePackages) {
		return util.ErrPermissionDenied
	}

	if err := packages_model.SetRepositoryLink(ctx, pkg.ID, repo.ID); err != nil {
		return fmt.Errorf("error while linking package '%v' to repo '%v' : %w", pkg.Name, repo.FullName(), err)
	}
	return nil
}

func canDoerManagePackage(ctx context.Context, pkg *packages_model.Package, doer *user_model.User) bool {
	span := trace.SpanFromContext(ctx)
	owner, err := user_model.GetUserByID(ctx, pkg.OwnerID)
	if err != nil {
		span.RecordError(err)
		return false
	}
	span.SetAttributes(attribute.Bool("actor_is_admin", doer.IsAdmin), attribute.Bool("package_owner_is_org", owner.IsOrganization()))
	if doer.IsAdmin {
		return true
	}
	if !owner.IsOrganization() {
		return doer.ID == pkg.OwnerID
	}

	teams, _ := org_model.GetUserOrgTeams(ctx, owner.ID, doer.ID)
	span.SetAttributes(attribute.Bool("doer_has_all_repo_admin", teams.HasAllRepoAdminAccess()))
	if teams.HasAllRepoAdminAccess() {
		return true
	}

	span.SetAttributes(attribute.Bool("doer_is_repo_admin", false))
	if pkg.RepoID != 0 {
		// old behavior: repo admin can manage the package linked to the repo
		teams, _ = org_model.GetUserRepoTeams(ctx, owner.ID, doer.ID, pkg.RepoID)
		for _, team := range teams {
			if team.AccessMode >= perm.AccessModeAdmin {
				span.SetAttributes(attribute.Bool("doer_is_repo_admin", true))
				return true
			}
		}
	}

	return false
}

func UnlinkFromRepository(ctx context.Context, pkg *packages_model.Package, doer *user_model.User) (err error) {
	ctx, span := startLinkChange(ctx, "unlink", pkg, doer)
	defer func() {
		outcome, failErr := linkOutcome(err)
		finishSpan(span, failErr, outcome)
	}()

	if pkg.RepoID == 0 {
		return util.ErrInvalidArgument
	}
	if !canDoerManagePackage(ctx, pkg, doer) {
		return util.ErrPermissionDenied
	}
	return packages_model.UnlinkRepository(ctx, pkg.ID)
}
