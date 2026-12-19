// Copyright 2021 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package private

import (
	"errors"
	"net/http"

	issues_model "gitea.dev/models/issues"
	"gitea.dev/models/unit"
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
	forRefs := 0
	for _, ref := range opts.RefFullNames {
		if ref.IsFor() {
			forRefs++
		}
	}
	op := startPrivateOp(ctx, "private_hook_proc_receive",
		attribute.Int64("repo_id", ctx.Repo.Repository.ID),
		attribute.Int64("actor_id", opts.UserID),
		attribute.Bool("is_wiki", opts.IsWiki),
		attribute.Int("hook_ref_count", len(opts.RefFullNames)),
		attribute.Int("agit_ref_count", forRefs),
	)
	defer op.end()
	if !git.DefaultFeatures().SupportProcReceive {
		op.setPrivateOutcome("refused_unsupported")
		ctx.Status(http.StatusNotFound)
		return
	}
	if !loadContextDoerPermission(ctx, opts.UserID, opts.UserExtDoerData) {
		return
	}
	op.setPrivateAttrs(attribute.Int("actor_pulls_access", int(ctx.Repo.Permission.UnitAccessMode(unit.TypePullRequests))))
	if forRefs > 0 {
		if refused := assertCanCreatePullRequest(ctx, opts); refused != "" {
			op.setPrivateOutcome(refused)
			return
		}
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
			op.refusePrivatef("refused_not_collaborator", http.StatusUnauthorized, "You must be a collaborator to create pull request.")
		} else if errors.Is(err, user_model.ErrBlockedUser) {
			op.refusePrivatef("refused_blocked", http.StatusUnauthorized, "Cannot create pull request because you are blocked by the repository owner.")
		} else {
			op.failPrivatef("agit.ProcReceive failed: %v", err)
		}

		return
	}

	op.setPrivateAttrs(attribute.Int("agit_result_count", len(results)))
	op.setPrivateOutcome("done")
	ctx.JSON(http.StatusOK, private.HookProcReceiveResult{
		Results: results,
	})
}
