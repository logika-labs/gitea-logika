// Copyright 2021 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package private

import (
	"errors"
	"fmt"
	"net/http"

	audit_model "gitea.dev/models/audit"
	issues_model "gitea.dev/models/issues"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/modules/git"
	"gitea.dev/modules/log"
	"gitea.dev/modules/private"
	repo_module "gitea.dev/modules/repository"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/util"
	"gitea.dev/modules/web"
	"gitea.dev/services/audit"
	gitea_context "gitea.dev/services/context"
	pull_service "gitea.dev/services/pull"
	repo_service "gitea.dev/services/repository"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

func hookPostReceiveCollectPushUpdates(opts *private.HookOptions, repo *repo_model.Repository) []*repo_module.PushUpdateOptions {
	updates := make([]*repo_module.PushUpdateOptions, 0, len(opts.OldCommitIDs))
	for i := range opts.OldCommitIDs {
		refFullName := opts.RefFullNames[i]

		// Only trigger activity updates for changes to branches or
		// tags.  Updates to other refs (eg, refs/notes, refs/changes,
		// or other less-standard refs spaces are ignored since there
		// may be a very large number of them).
		if refFullName.IsBranch() || refFullName.IsTag() {
			option := &repo_module.PushUpdateOptions{
				RefFullName:  refFullName,
				OldCommitID:  opts.OldCommitIDs[i],
				NewCommitID:  opts.NewCommitIDs[i],
				PusherID:     opts.UserID,
				PusherName:   opts.UserName,
				RepoUserName: repo.OwnerName,
				RepoName:     repo.Name,
			}
			updates = append(updates, option)
		}
	}
	return updates
}

func hookPostReceiveSyncDatabaseBranches(ctx *gitea_context.PrivateContext, op *privateOp, opts *private.HookOptions, repo *repo_model.Repository, updates []*repo_module.PushUpdateOptions) {
	branchNames := make([]string, 0, len(updates))
	for _, update := range updates {
		if !update.RefFullName.IsBranch() {
			continue
		}
		branchNames = append(branchNames, update.RefFullName.BranchName())
		if !update.IsDelRef() {
			pull_service.UpdatePullsRefs(ctx, repo, update)
		}
	}

	if len(branchNames) == 0 {
		return
	}

	gitRepo, err := git.RepositoryFromRequestContextOrOpen(ctx, repo)
	if err != nil {
		log.Error("failed to open git repo: %v", err)
		op.recordPrivateError(fmt.Errorf("open git repo: %w", err))
		return
	}

	if err = repo_service.SyncBranchesToDB(ctx, repo, opts.UserID, gitRepo, branchNames); err != nil {
		log.Error("failed to sync branch to DB: %v", err)
		op.recordPrivateError(fmt.Errorf("sync branches to DB: %w", err))
	}
}

// HookPostReceive updates services and users
func HookPostReceive(ctx *gitea_context.PrivateContext) {
	opts := web.GetForm[*private.HookOptions](ctx)
	op := startPrivateOp(ctx, "private_hook_post_receive",
		attribute.Int64("repo_id", ctx.Repo.Repository.ID),
		attribute.Int64("actor_id", opts.UserID),
		attribute.Bool("is_wiki", opts.IsWiki),
		attribute.Int("hook_ref_count", len(opts.RefFullNames)),
	)
	defer op.end()
	if opts.IsWiki {
		op.setPrivateOutcome("skipped_wiki")
		setting.PanicInDevOrTesting("wiki hook-post-receive is not supported")
		return
	}

	// In the post-receive hook, the git repo has received all changes,
	// So even if any error happens, nothing can be stopped or undone, so the errors should be skipped
	repo := ctx.Repo.Repository
	wasEmpty := repo.IsEmpty
	updates := hookPostReceiveCollectPushUpdates(opts, repo)
	op.setPrivateAttrs(attribute.Int("push_update_count", len(updates)), attribute.Bool("repo_was_empty", wasEmpty), attribute.Bool("repo_is_fork", repo.IsFork), attribute.String("repo_default_branch", repo.DefaultBranch))
	hookPostReceiveUpdateRepoByOptions(ctx, op, opts, repo) // push options are only honored while the repo is still empty
	hookPostReceiveSyncDatabaseBranches(ctx, op, opts, repo, updates)

	// handle async updates (e.g.: notification, cache management, repo update time, etc.)
	if err := repo_service.PushUpdates(updates...); err != nil {
		log.Error("failed to push updates: %v", err)
		op.recordPrivateError(fmt.Errorf("queue push updates: %w", err))
	}

	op.setPrivateOutcome("done")
	if wasEmpty && !repo.IsFork {
		op.setPrivateOutcome("done_no_trailer")
		ctx.JSON(http.StatusOK, private.HookPostReceiveResult{})
		return
	}
	hookPostReceiveRespondWithTrailer(ctx, opts, repo)
}

func hookPostReceiveUpdateRepoByOptions(ctx *gitea_context.PrivateContext, op *privateOp, opts *private.HookOptions, repo *repo_model.Repository) {
	isPrivate := opts.GitPushOptions.Bool(private.GitPushOptionRepoPrivate)
	isTemplate := opts.GitPushOptions.Bool(private.GitPushOptionRepoTemplate)
	// Handle Push Options
	if !isPrivate.Has() && !isTemplate.Has() {
		return
	}

	_, span := tracer.Start(op.spanCtx, "private_hook_post_receive.push_options", trace.WithAttributes(
		attribute.Bool("repo_is_empty", repo.IsEmpty),
		attribute.Bool("repo_is_private_before", repo.IsPrivate),
		attribute.Bool("repo_is_template_before", repo.IsTemplate),
		attribute.Bool("force_private", setting.Repository.ForcePrivate),
	))
	if isPrivate.Has() {
		span.SetAttributes(attribute.Bool("push_option_private", isPrivate.Value()))
	}
	if isTemplate.Has() {
		span.SetAttributes(attribute.Bool("push_option_template", isTemplate.Value()))
	}
	span.SetAttributes(
		attribute.String("push_option_private_raw", opts.GitPushOptions[private.GitPushOptionRepoPrivate]),
		attribute.String("push_option_template_raw", opts.GitPushOptions[private.GitPushOptionRepoTemplate]),
	)
	outcome := "skipped_not_admin"
	defer func() {
		span.SetAttributes(
			attribute.String("outcome", outcome),
			attribute.Bool("repo_is_private_after", repo.IsPrivate),
			attribute.Bool("repo_is_template_after", repo.IsTemplate),
		)
		span.End()
	}()

	if !loadContextDoerPermission(ctx, opts.UserID, opts.UserExtDoerData) {
		outcome = "failed"
		span.SetStatus(codes.Error, "load pusher permission failed")
		return
	}
	span.SetAttributes(attribute.Bool("actor_is_repo_admin", ctx.Repo.Permission.IsAdmin()), attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin))

	if !ctx.Repo.Permission.IsAdmin() {
		return
	}

	// Only honor these options while the repo is still empty (the push-to-create
	// case). On a populated repo a bare "git push -o repo.private=..." would
	// silently flip visibility, bypassing the audit log, webhooks and notifications.
	if !repo.IsEmpty {
		outcome = "skipped_not_empty"
		return
	}
	outcome = "applied"

	// The repo is empty and being initialized by this push, so there is no
	// dependent state (webhooks, notifications, visibility fan-out) to reconcile
	// yet; setting the flags directly is sufficient in this push-to-create case.
	if isPrivate.Has() && repo.IsPrivate != isPrivate.Value() &&
		(isPrivate.Value() || !setting.Repository.ForcePrivate || ctx.Doer.IsAdmin) {
		repo.IsPrivate = isPrivate.Value()
		if err := repo_model.UpdateRepositoryColsNoAutoTime(ctx, repo, "is_private"); err != nil {
			log.Error("failed to update repo is_private: %v", err)
			outcome = "failed"
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		} else {
			audit.RecordAs(ctx, ctx.Doer, audit_model.RepositoryVisibility, repo, "visibility", repo.IsPrivate)
		}
	}
	if isTemplate.Has() && repo.IsTemplate != isTemplate.Value() {
		repo.IsTemplate = isTemplate.Value()
		if err := repo_model.UpdateRepositoryColsNoAutoTime(ctx, repo, "is_template"); err != nil {
			log.Error("failed to update repo is_template: %v", err)
			outcome = "failed"
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
	}
}

func hookPostReceiveRespondWithTrailer(ctx *gitea_context.PrivateContext, opts *private.HookOptions, repo *repo_model.Repository) {
	results := make([]private.HookPostReceiveBranchResult, 0, len(opts.OldCommitIDs))
	baseRepo := repo
	if repo.IsFork {
		if err := repo.GetBaseRepo(ctx); err != nil {
			ctx.PrivateInternalErrorf("failed to load base repo: %v", err)
			return
		}
		if repo.BaseRepo.AllowsPulls(ctx) {
			baseRepo = repo.BaseRepo
		}
	}

	if !baseRepo.AllowsPulls(ctx) {
		// We can stop there's no need to go any further
		ctx.JSON(http.StatusOK, private.HookPostReceiveResult{})
		return
	}

	// Now handle the pull request notification trailers
	for i := range opts.OldCommitIDs {
		refFullName := opts.RefFullNames[i]
		newCommitID := opts.NewCommitIDs[i]

		// If we've pushed a branch (and not deleted it)
		if !git.IsEmptyCommitID(newCommitID) && refFullName.IsBranch() {
			branch := refFullName.BranchName()

			if branch == baseRepo.DefaultBranch && !repo.IsFork {
				// If our branch is the default branch of an unforked repo - there's no PR to create or refer to
				results = append(results, private.HookPostReceiveBranchResult{})
				continue
			}

			pr, err := issues_model.GetUnmergedPullRequest(ctx, repo.ID, baseRepo.ID, branch, baseRepo.DefaultBranch, issues_model.PullRequestFlowGithub)
			if err != nil && !errors.Is(err, util.ErrNotExist) {
				ctx.PrivateInternalErrorf("failed to get active PR for branch %s: %v", branch, err)
				return
			}
			if pr == nil {
				results = append(results, private.HookPostReceiveBranchResult{
					Message: setting.Git.PullRequestPushMessage && baseRepo.AllowsPulls(ctx),
					Create:  true,
					Branch:  branch,
					URL:     fmt.Sprintf("%s/pulls/new/%s", repo.HTMLURL(), util.PathEscapeSegments(branch)),
				})
			} else {
				results = append(results, private.HookPostReceiveBranchResult{
					Message: setting.Git.PullRequestPushMessage && baseRepo.AllowsPulls(ctx),
					Create:  false,
					Branch:  branch,
					URL:     fmt.Sprintf("%s/pulls/%d", baseRepo.HTMLURL(), pr.Index),
				})
			}
		}
	}
	ctx.JSON(http.StatusOK, private.HookPostReceiveResult{Results: results})
}
