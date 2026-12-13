// Copyright 2021 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package private

import (
	"errors"
	"net/http"
	"slices"

	issues_model "gitea.dev/models/issues"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/git"
	"gitea.dev/modules/private"
	"gitea.dev/modules/web"
	"gitea.dev/services/agit"
	gitea_context "gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
)

// HookProcReceive proc-receive hook - only handles agit Proc-Receive requests at present
func HookProcReceive(ctx *gitea_context.PrivateContext) {
	opts := web.GetForm[*private.HookOptions](ctx)
	if !git.DefaultFeatures().SupportProcReceive {
		ctx.Status(http.StatusNotFound)
		return
	}
	s := startCheck(ctx, "git_proc_receive",
		attribute.Int64("repo_id", ctx.Repo.Repository.ID),
		attribute.Int64("user_id", opts.UserID),
		attribute.Int("refs_received", len(opts.RefFullNames)),
		attribute.Bool("has_for_ref", slices.ContainsFunc(opts.RefFullNames, git.RefName.IsFor)))
	defer s.end()
	if !loadContextDoerPermission(ctx, opts.UserID, opts.UserExtDoerData) {
		s.outcome = "error"
		return
	}
	if slices.ContainsFunc(opts.RefFullNames, git.RefName.IsFor) && !assertCanCreatePullRequest(ctx, opts, s) {
		return
	}

	results, err := agit.ProcReceive(ctx, ctx.Repo.Repository, ctx.Repo.GitRepo, &agit.ProcReceiveOptions{
		OldCommitIDs:   opts.OldCommitIDs,
		NewCommitIDs:   opts.NewCommitIDs,
		RefFullNames:   opts.RefFullNames,
		GitPushOptions: opts.GitPushOptions,
		Doer:           ctx.Doer,
	})
	if err != nil {
		if errors.Is(err, issues_model.ErrMustCollaborator) {
			s.refuse("refused_not_collaborator", http.StatusUnauthorized, "You must be a collaborator to create pull request.")
		} else if errors.Is(err, user_model.ErrBlockedUser) {
			s.refuse("refused_blocked_user", http.StatusUnauthorized, "Cannot create pull request because you are blocked by the repository owner.")
		} else {
			s.internal("agit.ProcReceive failed: %v", err)
		}

		return
	}
	failedRefs := 0
	for _, result := range results {
		if result.Err != "" {
			failedRefs++
		}
	}
	s.set(attribute.Int("results_returned", len(results)), attribute.Int("ref_results_failed", failedRefs))
	if failedRefs > 0 {
		s.outcome = "allowed_partial"
	}

	ctx.JSON(http.StatusOK, private.HookProcReceiveResult{
		Results: results,
	})
}
