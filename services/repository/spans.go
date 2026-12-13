// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repository

import (
	"context"
	"errors"

	"xorm.io/builder"

	"gitea.dev/models/db"
	git_model "gitea.dev/models/git"
	"gitea.dev/models/organization"
	"gitea.dev/models/perm"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/git"
	"gitea.dev/modules/logika"
	repo_module "gitea.dev/modules/repository"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// refusalOutcome names a refusal the caller caused (a missing record, a duplicate, a denied or invalid request);
// it is empty for anything else, which is an error.
func refusalOutcome(err error) string {
	switch {
	case errors.Is(err, util.ErrNotExist):
		return "refused_not_found"
	case errors.Is(err, util.ErrAlreadyExist):
		return "refused_exists"
	case errors.Is(err, util.ErrPermissionDenied):
		return "refused_permission"
	case errors.Is(err, util.ErrInvalidArgument), errors.Is(err, util.ErrContentTooLarge), errors.Is(err, util.ErrUnprocessableContent):
		return "refused_invalid"
	}
	return ""
}

// finishSpan closes span with okOutcome when err is nil, with specific when it names the refusal, with the generic
// refusal the error's kind gives, and otherwise fails the span.
func finishSpan(span trace.Span, okOutcome, specific string, err error) {
	outcome := okOutcome
	if err != nil {
		switch {
		case specific != "":
			outcome = specific
		case refusalOutcome(err) != "":
			outcome = refusalOutcome(err)
		default:
			outcome = "error"
			logika.Fail(span, err)
		}
	}
	span.SetAttributes(attribute.String("outcome", outcome))
	span.End()
}

// CreateRepositoryDirectly creates a repository for owner on behalf of doer.
func CreateRepositoryDirectly(ctx context.Context, doer, owner *user_model.User, opts CreateRepoOptions, needsUpdateToReady bool) (repo *repo_model.Repository, err error) {
	ctx, span := logika.Tracer.Start(ctx, "repo_create", trace.WithAttributes(
		attribute.Int64("actor_user_id", doer.ID),
		attribute.Int64("owner_user_id", owner.ID),
		attribute.Bool("actor_is_admin", doer.IsAdmin),
		attribute.Int("owner_repo_count", owner.NumRepos),
		attribute.Int("owner_repo_limit", owner.MaxCreationLimit()),
		attribute.Bool("repo_auto_init", opts.AutoInit),
		attribute.Bool("repo_is_mirror", opts.IsMirror),
		attribute.Bool("repo_is_private", opts.IsPrivate),
	))
	defer func() {
		specific := ""
		if repo_model.IsErrReachLimitOfRepo(err) {
			specific = "refused_repo_limit"
		}
		if repo != nil && err == nil {
			span.SetAttributes(attribute.Int64("repo_id", repo.ID), attribute.Bool("repo_is_empty_after", repo.IsEmpty))
		}
		finishSpan(span, "created", specific, err)
	}()
	return createRepositoryDirectly(ctx, doer, owner, opts, needsUpdateToReady)
}

// DeleteRepositoryDirectly deletes the repository's records and then its files.
func DeleteRepositoryDirectly(ctx context.Context, repoID int64, ignoreOrgTeams ...bool) (err error) {
	ctx, span := logika.Tracer.Start(ctx, "repo_delete", trace.WithAttributes(attribute.Int64("repo_id", repoID)))
	defer func() {
		if err == nil {
			remaining, countErr := db.GetEngine(ctx).ID(repoID).Count(new(repo_model.Repository))
			if countErr == nil {
				span.SetAttributes(attribute.Int64("repo_rows_after", remaining))
			}
		}
		finishSpan(span, "deleted", "", err)
	}()
	return deleteRepositoryDirectly(ctx, repoID, ignoreOrgTeams...)
}

// leftover records a failure to remove what a deleted repository owned, which the deletion carries on from.
func leftover(ctx context.Context, err error) {
	logika.Fail(trace.SpanFromContext(ctx), err)
}

// ForkRepository forks a repository.
func ForkRepository(ctx context.Context, doer, owner *user_model.User, opts ForkRepoOptions) (fork *repo_model.Repository, err error) {
	ctx, span := logika.Tracer.Start(ctx, "repo_fork", trace.WithAttributes(
		attribute.Int64("actor_user_id", doer.ID),
		attribute.Int64("owner_user_id", owner.ID),
		attribute.Int64("repo_id", opts.BaseRepo.ID),
		attribute.Bool("repo_is_private", opts.BaseRepo.IsPrivate),
		attribute.Int("repo_forks_before", opts.BaseRepo.NumForks),
		attribute.Bool("actor_is_admin", doer.IsAdmin),
		attribute.Int("owner_repo_count", owner.NumRepos),
		attribute.Int("owner_repo_limit", owner.MaxCreationLimit()),
	))
	defer func() {
		specific := ""
		switch {
		case errors.Is(err, user_model.ErrBlockedUser):
			specific = "refused_blocked"
		case repo_model.IsErrReachLimitOfRepo(err):
			specific = "refused_repo_limit"
		case IsErrForkAlreadyExist(err):
			specific = "refused_fork_exists"
		}
		if fork != nil && err == nil {
			span.SetAttributes(attribute.Int64("fork_repo_id", fork.ID), attribute.Bool("fork_is_private", fork.IsPrivate))
			if base, getErr := repo_model.GetRepositoryByID(ctx, opts.BaseRepo.ID); getErr == nil {
				span.SetAttributes(attribute.Int("repo_forks_after", base.NumForks))
			}
		}
		finishSpan(span, "forked", specific, err)
	}()
	return forkRepository(ctx, doer, owner, opts)
}

// StartRepositoryTransfer transfers a repository to a new owner, or leaves it pending the owner's acceptance.
func StartRepositoryTransfer(ctx context.Context, doer, newOwner *user_model.User, repo *repo_model.Repository, teams []*organization.Team) (err error) {
	ctx, span := logika.Tracer.Start(ctx, "repo_transfer_start", trace.WithAttributes(
		attribute.Int64("repo_id", repo.ID),
		attribute.Int64("actor_user_id", doer.ID),
		attribute.Int64("repo_owner_before_user_id", repo.OwnerID),
		attribute.Int64("transfer_new_owner_user_id", newOwner.ID),
		attribute.Bool("transfer_new_owner_is_organization", newOwner.IsOrganization()),
		attribute.String("repo_name", repo.Name),
		attribute.Bool("actor_is_admin", doer.IsAdmin),
	))
	defer func() {
		specific := ""
		if IsRepositoryLimitReached(err) {
			specific = "refused_repo_limit"
		}
		if err == nil {
			if stored, getErr := repo_model.GetRepositoryByID(ctx, repo.ID); getErr == nil {
				span.SetAttributes(attribute.Int64("repo_owner_after_user_id", stored.OwnerID))
				outcome := "transfer_pending"
				if stored.OwnerID == newOwner.ID {
					outcome = "transferred"
				}
				span.SetAttributes(attribute.String("outcome", outcome))
				span.End()
				return
			}
		}
		finishSpan(span, "transferred", specific, err)
	}()
	return startRepositoryTransfer(ctx, doer, newOwner, repo, teams)
}

// AcceptTransferOwnership completes a pending transfer on behalf of the recipient.
func AcceptTransferOwnership(ctx context.Context, repo *repo_model.Repository, doer *user_model.User) (err error) {
	ctx, span := logika.Tracer.Start(ctx, "repo_transfer_accept", trace.WithAttributes(
		attribute.Int64("repo_id", repo.ID),
		attribute.Int64("actor_user_id", doer.ID),
		attribute.Int64("repo_owner_before_user_id", repo.OwnerID),
	))
	defer func() {
		specific := ""
		if IsRepositoryLimitReached(err) {
			specific = "refused_repo_limit"
		}
		if err == nil {
			if stored, getErr := repo_model.GetRepositoryByID(ctx, repo.ID); getErr == nil {
				span.SetAttributes(attribute.Int64("repo_owner_after_user_id", stored.OwnerID))
			}
		}
		finishSpan(span, "accepted", specific, err)
	}()
	return acceptTransferOwnership(ctx, repo, doer)
}

// ChangeRepositoryName renames a repository's directory and record.
func ChangeRepositoryName(ctx context.Context, doer *user_model.User, repo *repo_model.Repository, newRepoName string) (err error) {
	ctx, span := logika.Tracer.Start(ctx, "repo_rename", trace.WithAttributes(
		attribute.Int64("repo_id", repo.ID),
		attribute.Int64("actor_user_id", doer.ID),
		attribute.String("repo_name_before", repo.Name),
		attribute.String("repo_rename_requested", newRepoName),
	))
	defer func() {
		if err == nil {
			if stored, getErr := repo_model.GetRepositoryByID(ctx, repo.ID); getErr == nil {
				span.SetAttributes(attribute.String("repo_lower_name_after", stored.LowerName))
			}
		}
		finishSpan(span, "renamed", "", err)
	}()
	return changeRepositoryNameAndNotify(ctx, doer, repo, newRepoName)
}

// UpdateRepository saves the repository's settings; a visibility change also moves its forks and clears what only
// a public repository may have.
func UpdateRepository(ctx context.Context, repo *repo_model.Repository, visibilityChanged bool) (err error) {
	ctx, span := logika.Tracer.Start(ctx, "repo_update", trace.WithAttributes(
		attribute.Int64("repo_id", repo.ID),
		attribute.Bool("repo_visibility_changed", visibilityChanged),
		attribute.Bool("repo_is_private", repo.IsPrivate),
	))
	defer func() {
		if err == nil && visibilityChanged && repo.IsPrivate {
			if stars, countErr := db.GetEngine(ctx).Where("repo_id = ?", repo.ID).Count(new(repo_model.Star)); countErr == nil {
				span.SetAttributes(attribute.Int64("repo_stars_after", stars))
			}
			if watches, countErr := db.GetEngine(ctx).Where("repo_id = ?", repo.ID).Count(new(repo_model.Watch)); countErr == nil {
				span.SetAttributes(attribute.Int64("repo_watchers_after", watches))
			}
			if publicForks, countErr := db.GetEngine(ctx).Where("fork_id = ? AND is_private = ?", repo.ID, false).Count(new(repo_model.Repository)); countErr == nil {
				span.SetAttributes(attribute.Int64("repo_public_forks_after", publicForks))
			}
		}
		finishSpan(span, "updated", "", err)
	}()
	return updateRepositoryTx(ctx, repo, visibilityChanged)
}

// AddOrUpdateCollaborator gives u the access mode on repo.
func AddOrUpdateCollaborator(ctx context.Context, repo *repo_model.Repository, u *user_model.User, mode perm.AccessMode) (err error) {
	ctx, span := logika.Tracer.Start(ctx, "repo_collaborator_set", trace.WithAttributes(
		attribute.Int64("repo_id", repo.ID),
		attribute.Int64("collaborator_user_id", u.ID),
		attribute.Int("collaborator_access_mode_requested", int(mode)),
	))
	defer func() {
		specific := ""
		switch {
		case errors.Is(err, perm.ErrInvalidAccessMode):
			specific = "refused_access_mode"
		case errors.Is(err, user_model.ErrBlockedUser):
			specific = "refused_blocked"
		}
		if err == nil {
			if stored, has, getErr := db.Get[repo_model.Collaboration](ctx, builder.Eq{"repo_id": repo.ID, "user_id": u.ID}); getErr == nil && has {
				span.SetAttributes(attribute.Int("collaborator_access_mode_stored", int(stored.Mode)))
			}
		}
		finishSpan(span, "set", specific, err)
	}()
	return addOrUpdateCollaborator(ctx, repo, u, mode)
}

// RenameBranch renames a branch; a non-empty message says why nothing was renamed.
func RenameBranch(ctx context.Context, repo *repo_model.Repository, doer *user_model.User, from, to string) (msg string, err error) {
	ctx, span := logika.Tracer.Start(ctx, "branch_rename", trace.WithAttributes(
		attribute.Int64("repo_id", repo.ID),
		attribute.Int64("actor_user_id", doer.ID),
		attribute.String("branch_name_from", from),
		attribute.String("branch_name_to", to),
	))
	defer func() {
		if err == nil && msg == "" {
			toExists, _ := git_model.IsBranchExist(ctx, repo.ID, to)
			fromExists, _ := git_model.IsBranchExist(ctx, repo.ID, from)
			span.SetAttributes(attribute.Bool("branch_to_exists_after", toExists), attribute.Bool("branch_from_exists_after", fromExists))
		}
		if err == nil && msg != "" {
			span.SetAttributes(attribute.String("outcome", "refused_"+msg))
			span.End()
			return
		}
		finishSpan(span, "renamed", "", err)
	}()
	return renameBranch(ctx, repo, doer, from, to)
}

// DeleteBranch deletes a branch the doer may delete.
func DeleteBranch(ctx context.Context, doer *user_model.User, repo *repo_model.Repository, gitRepo *git.Repository, branchName string) (err error) {
	ctx, span := logika.Tracer.Start(ctx, "branch_delete", trace.WithAttributes(
		attribute.Int64("repo_id", repo.ID),
		attribute.Int64("actor_user_id", doer.ID),
		attribute.String("branch_name", branchName),
		attribute.Bool("branch_is_default", branchName == repo.DefaultBranch),
	))
	defer func() {
		if err == nil {
			exists, _ := git_model.IsBranchExist(ctx, repo.ID, branchName)
			span.SetAttributes(attribute.Bool("branch_exists_after", exists))
		}
		finishSpan(span, "deleted", "", err)
	}()
	return deleteBranch(ctx, doer, repo, gitRepo, branchName)
}

// pushQueueHandleUpdates processes the ref updates of one push.
func pushQueueHandleUpdates(optsList []*repo_module.PushUpdateOptions) (err error) {
	if len(optsList) == 0 {
		return nil
	}
	branches, tags, deletes := 0, 0, 0
	for _, opts := range optsList {
		switch {
		case opts.RefFullName.IsBranch():
			branches++
		case opts.RefFullName.IsTag():
			tags++
		}
		if opts.IsDelRef() {
			deletes++
		}
	}
	_, span := logika.Tracer.Start(context.Background(), "repo_push_process", trace.WithAttributes(
		attribute.Int("push_ref_updates", len(optsList)),
		attribute.Int("push_branch_updates", branches),
		attribute.Int("push_tag_updates", tags),
		attribute.Int("push_ref_deletes", deletes),
		attribute.Int64("actor_user_id", optsList[0].PusherID),
	))
	defer func() {
		finishSpan(span, "processed", "", err)
	}()
	return handlePushUpdates(optsList)
}

// TeamAddRepository gives a team access to one of its organization's repositories.
func TeamAddRepository(ctx context.Context, t *organization.Team, repo *repo_model.Repository) (err error) {
	ctx, span := logika.Tracer.Start(ctx, "repo_team_add", trace.WithAttributes(
		attribute.Int64("repo_id", repo.ID),
		attribute.Int64("team_id", t.ID),
		attribute.Int64("team_org_id", t.OrgID),
		attribute.Int64("repo_owner_user_id", repo.OwnerID),
		attribute.String("repo_name", repo.Name),
	))
	defer func() {
		specific := ""
		if err != nil && repo.OwnerID != t.OrgID {
			specific = "refused_not_org_repo"
		}
		if err == nil {
			span.SetAttributes(attribute.Bool("team_has_repo_after", organization.HasTeamRepo(ctx, t.OrgID, t.ID, repo.ID)))
		}
		finishSpan(span, "added", specific, err)
	}()
	return teamAddRepository(ctx, t, repo)
}
