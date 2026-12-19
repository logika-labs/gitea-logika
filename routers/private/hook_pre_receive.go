// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package private

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	git_model "gitea.dev/models/git"
	issues_model "gitea.dev/models/issues"
	"gitea.dev/models/unit"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/git"
	"gitea.dev/modules/git/gitcmd"
	"gitea.dev/modules/private"
	"gitea.dev/modules/util"
	"gitea.dev/modules/web"
	"gitea.dev/services/agit"
	gitea_context "gitea.dev/services/context"
	pull_service "gitea.dev/services/pull"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

type preReceiveContext struct {
	*gitea_context.PrivateContext
	env  []string
	opts *private.HookOptions

	// this context should only contain shared variables, mutable variables like "current branch name" shouldn't be put here
	canWriteCodeUnitCached *bool
	protectedTags          []*git_model.ProtectedTag

	op  *privateOp
	ref *refDecision // the ref being decided, nil outside HookPreReceive
}

// refDecision is one pushed ref's decision, logged as a child span of the hook's.
type refDecision struct {
	span    trace.Span
	outcome string
	err     error
}

func (ctx *preReceiveContext) startRef(refFullName git.RefName, oldCommitID, newCommitID string) {
	if ctx.op == nil {
		return
	}
	kind := "other"
	switch {
	case refFullName.IsBranch():
		kind = "branch"
	case refFullName.IsTag():
		kind = "tag"
	case refFullName.IsFor():
		kind = "for"
	}
	_, span := tracer.Start(ctx.op.spanCtx, "private_hook_pre_receive.ref", trace.WithAttributes(
		attribute.String("ref_name", refFullName.String()),
		attribute.String("ref_kind", kind),
		attribute.Bool("ref_create", git.IsEmptyCommitID(oldCommitID)),
		attribute.Bool("ref_delete", git.IsEmptyCommitID(newCommitID)),
		attribute.Int64("actor_id", ctx.opts.UserID),
		attribute.Int64("pull_request_id", ctx.opts.PullRequestID),
		attribute.Bool("is_wiki", ctx.opts.IsWiki),
		attribute.Int("actor_code_access", int(ctx.Repo.Permission.UnitAccessMode(unit.TypeCode))),
		attribute.Int("actor_pulls_access", int(ctx.Repo.Permission.UnitAccessMode(unit.TypePullRequests))),
	))
	ctx.ref = &refDecision{span: span}
}

func (ctx *preReceiveContext) endRef() (outcome string) {
	r := ctx.ref
	if r == nil {
		return ""
	}
	ctx.ref = nil
	if r.err != nil {
		r.span.RecordError(r.err)
		r.span.SetStatus(codes.Error, r.err.Error())
	}
	if r.outcome == "" {
		r.outcome = "unlabelled" // an exit no branch named: the event's outcome rule fires on it
	}
	r.span.SetAttributes(attribute.String("outcome", r.outcome))
	r.span.End()
	return r.outcome
}

func (ctx *preReceiveContext) setRefAttrs(attrs ...attribute.KeyValue) {
	if ctx.ref != nil {
		ctx.ref.span.SetAttributes(attrs...)
	}
}

func (ctx *preReceiveContext) setRefOutcome(outcome string) {
	if ctx.ref != nil {
		ctx.ref.outcome = outcome
		ctx.ref.span.SetAttributes(attribute.String("outcome", outcome))
	}
}

func (ctx *preReceiveContext) refuseRef(outcome string, status int, format string, args ...any) {
	ctx.setRefOutcome(outcome)
	ctx.PrivateUserErrorf(status, format, args...)
}

func (ctx *preReceiveContext) failRef(format string, args ...any) {
	s := fmt.Sprintf(format, args...)
	if ctx.ref != nil {
		ctx.ref.err = errors.New(s)
	}
	ctx.setRefOutcome("failed")
	ctx.PrivateInternalErrorf("%s", s)
}

func (ctx *preReceiveContext) canWriteCodeUnit() bool {
	if ctx.canWriteCodeUnitCached == nil {
		ctx.canWriteCodeUnitCached = new(ctx.Repo.Permission.CanWrite(unit.TypeCode))
	}
	return *ctx.canWriteCodeUnitCached
}

// canWriteCodeRef returns true if pusher can write to the code ref (branch/tag/commit)
func (ctx *preReceiveContext) canWriteCodeRef(refFullName git.RefName) bool {
	if ctx.canWriteCodeUnit() {
		return true
	}
	// then check whether if the pusher is a maintainer who can write the PR author's head repo branch
	if !refFullName.IsBranch() {
		return false
	}
	allowed := issues_model.CanMaintainerWriteToBranch(ctx, ctx.Repo.Permission, refFullName.BranchName(), ctx.Doer)
	ctx.setRefAttrs(attribute.Bool("maintainer_edit_allowed", allowed))
	return allowed
}

// assertCanWriteRef returns true if pusher can write to the code ref, otherwise it responds with 403 Forbidden and returns false
func (ctx *preReceiveContext) assertCanWriteRef(refFullName git.RefName) bool {
	if !ctx.canWriteCodeRef(refFullName) {
		if ctx.Written() {
			return false
		}
		ctx.refuseRef("refused_permission", http.StatusForbidden, "User permission denied for writing.")
		return false
	}
	return true
}

// assertCanCreatePullRequest answers 403 and returns the refusal's outcome when the pusher can't open a pull request here, else ""
func assertCanCreatePullRequest(ctx *gitea_context.PrivateContext, opts *private.HookOptions) string {
	canReadPullRequests := ctx.Repo.Permission.CanRead(unit.TypePullRequests)
	if !canReadPullRequests || opts.IsWiki {
		ctx.PrivateUserErrorf(http.StatusForbidden, "%s", util.Iif(canReadPullRequests, "Pull requests are not supported on the wiki.", "User permission denied for creating pull-request."))
		return util.Iif(canReadPullRequests, "refused_wiki_pull", "refused_pulls_permission")
	}
	return ""
}

// HookPreReceive checks whether a individual commit is acceptable
func HookPreReceive(ctx *gitea_context.PrivateContext) {
	opts := web.GetForm[*private.HookOptions](ctx)
	op := startPrivateOp(ctx, "private_hook_pre_receive",
		attribute.Int64("repo_id", ctx.Repo.Repository.ID),
		attribute.Int64("actor_id", opts.UserID),
		attribute.Int64("pull_request_id", opts.PullRequestID),
		attribute.Bool("is_wiki", opts.IsWiki),
		attribute.Int("hook_ref_count", len(opts.OldCommitIDs)),
	)
	defer op.end()
	if !loadContextDoerPermission(ctx, opts.UserID, opts.UserExtDoerData) {
		return
	}

	ourCtx := &preReceiveContext{
		PrivateContext: ctx,
		env:            generateGitEnv(opts), // Generate git environment for checking commits
		opts:           opts,
		op:             op,
	}

	accepted := 0
	// Iterate across the provided old commit IDs
	for i := range opts.OldCommitIDs {
		oldCommitID := opts.OldCommitIDs[i]
		newCommitID := opts.NewCommitIDs[i]
		refFullName := opts.RefFullNames[i]

		ourCtx.startRef(refFullName, oldCommitID, newCommitID)
		switch {
		case refFullName.IsBranch():
			preReceiveBranch(ourCtx, oldCommitID, newCommitID, refFullName)
		case refFullName.IsTag():
			preReceiveTag(ourCtx, refFullName)
		case git.DefaultFeatures().SupportProcReceive && refFullName.IsFor():
			preReceiveFor(ourCtx, refFullName)
		default:
			if ourCtx.assertCanWriteRef(refFullName) {
				ourCtx.setRefOutcome("accepted")
			}
		}
		refOutcome := ourCtx.endRef()
		if ctx.Written() {
			op.setPrivateAttrs(attribute.Int("hook_refs_accepted", accepted), attribute.String("refused_ref", refFullName.String()))
			op.setPrivateOutcome("refused")
			return
		}
		if strings.HasPrefix(refOutcome, "accepted") {
			accepted++
		}
	}

	op.setPrivateAttrs(attribute.Int("hook_refs_accepted", accepted))
	op.setPrivateOutcome("accepted")
	ctx.PlainText(http.StatusOK, "ok")
}

func preReceiveBranch(ctx *preReceiveContext, oldCommitID, newCommitID string, refFullName git.RefName) {
	branchName := refFullName.BranchName()

	if !ctx.assertCanWriteRef(refFullName) {
		return
	}

	repo := ctx.Repo.Repository
	gitRepo := ctx.Repo.GitRepo
	objectFormat := ctx.Repo.GetObjectFormat()

	defaultBranch := repo.DefaultBranch
	if ctx.opts.IsWiki && repo.DefaultWikiBranch != "" {
		defaultBranch = repo.DefaultWikiBranch
	}
	ctx.setRefAttrs(attribute.Bool("branch_is_default", branchName == defaultBranch))
	if branchName == defaultBranch && newCommitID == objectFormat.EmptyObjectID().String() {
		ctx.refuseRef("refused_default_branch_delete", http.StatusForbidden, "Branch %s is the default branch and cannot be deleted", branchName)
		return
	}

	protectBranch, err := git_model.GetFirstMatchProtectedBranchRule(ctx, repo.ID, branchName)
	if err != nil {
		ctx.failRef("Unable to get protected branch: %v", err)
		return
	}

	// Allow pushes to non-protected branches
	if protectBranch == nil {
		ctx.setRefAttrs(attribute.Int64("protected_rule_id", 0))
		ctx.setRefOutcome("accepted")
		return
	}
	protectBranch.Repo = repo
	ctx.setRefAttrs(
		attribute.Int64("protected_rule_id", protectBranch.ID),
		attribute.Bool("rule_enable_push", protectBranch.CanPush),
		attribute.Bool("rule_push_allowlist_enabled", protectBranch.EnableWhitelist),
		attribute.Int64Slice("rule_push_allowlist_user_ids", protectBranch.WhitelistUserIDs),
		attribute.Int("rule_push_allowlist_team_count", len(protectBranch.WhitelistTeamIDs)),
		attribute.Bool("rule_push_allowlist_deploy_keys", protectBranch.WhitelistDeployKeys),
		attribute.Bool("rule_enable_force_push", protectBranch.CanForcePush),
		attribute.Bool("rule_requires_signed_commits", protectBranch.RequireSignedCommits),
		attribute.Int64("rule_required_approvals", protectBranch.RequiredApprovals),
	)

	// This ref is a protected branch.
	//
	// First of all we need to enforce absolutely:
	//
	// 1. Detect and prevent deletion of the branch
	if newCommitID == objectFormat.EmptyObjectID().String() {
		ctx.refuseRef("refused_protected_delete", http.StatusForbidden, "Branch %s is protected from deletion", branchName)
		return
	}

	isForcePush := false

	// 2. Disallow force pushes to protected branches
	if oldCommitID != objectFormat.EmptyObjectID().String() {
		output, _, err := gitcmd.NewCommand("rev-list", "--max-count=1").
			AddDynamicArguments(oldCommitID, "^"+newCommitID).
			WithEnv(ctx.env).WithRepo(repo).RunStdString(ctx)
		if err != nil {
			ctx.failRef("Unable to detect force push between %s and %s in %s: %v", oldCommitID, newCommitID, repo.FullName(), err)
			return
		} else if len(output) > 0 {
			ctx.setRefAttrs(attribute.Bool("push_is_force", true))
			if protectBranch.CanForcePush {
				isForcePush = true
			} else {
				ctx.refuseRef("refused_force_push", http.StatusForbidden, "Branch %s is protected from force push", branchName)
				return
			}
		}
	}
	ctx.setRefAttrs(attribute.Bool("push_is_force", isForcePush))

	// 3. Enforce require signed commits
	if protectBranch.RequireSignedCommits {
		err := verifyCommits(ctx, oldCommitID, newCommitID, gitRepo, ctx.env)
		if err != nil {
			errUnverified, ok := err.(*errUnverifiedCommit)
			if !ok {
				ctx.failRef("Unable to check commits from %s to %s: %v", oldCommitID, newCommitID, err)
				return
			}
			ctx.setRefAttrs(attribute.Bool("unsigned_commit_found", true))
			ctx.refuseRef("refused_unsigned", http.StatusForbidden, "Branch %s is protected from unverified commit %s", branchName, errUnverified.sha)
			return
		}
		ctx.setRefAttrs(attribute.Bool("unsigned_commit_found", false))
	}

	// Now there are several tests which can be overridden:
	//
	// 4. Check protected file patterns - this is overridable from the UI
	changedProtectedfiles := false
	protectedFilePath := ""

	globs := protectBranch.GetProtectedFilePatterns()
	if len(globs) > 0 {
		_, err := pull_service.CheckFileProtection(ctx, gitRepo, branchName, oldCommitID, newCommitID, globs, 1, ctx.env)
		if err != nil {
			errFilePathProtected, ok := errors.AsType[pull_service.ErrFilePathProtected](err)
			if !ok {
				ctx.failRef("Unable to check file protection for commits from %s to %s: %v", oldCommitID, newCommitID, err)
				return
			}

			changedProtectedfiles = true
			protectedFilePath = errFilePathProtected.Path
		}
	}
	ctx.setRefAttrs(attribute.Int("rule_protected_file_patterns", len(globs)), attribute.Bool("push_changes_protected_files", changedProtectedfiles))

	// 5. Check if the doer is allowed to push (and force-push if the incoming push is a force-push)
	var canPush bool
	if ctx.opts.UserID == user_model.DeployKeyUserID {
		// This flag is only ever true if protectBranch.CanForcePush is true
		if isForcePush {
			canPush = !changedProtectedfiles && protectBranch.CanPush && (!protectBranch.EnableForcePushAllowlist || protectBranch.ForcePushAllowlistDeployKeys)
		} else {
			canPush = !changedProtectedfiles && protectBranch.CanPush && (!protectBranch.EnableWhitelist || protectBranch.WhitelistDeployKeys)
		}
	} else {
		if isForcePush {
			canPush = !changedProtectedfiles && protectBranch.CanUserForcePush(ctx, ctx.Doer, ctx.Repo.Permission)
		} else {
			canPush = !changedProtectedfiles && protectBranch.CanUserPush(ctx, ctx.Doer, ctx.Repo.Permission)
		}
	}

	// 6. If we're not allowed to push directly
	if canPush {
		ctx.setRefOutcome("accepted")
	} else {
		// Is this is a merge from the UI/API?
		if ctx.opts.PullRequestID == 0 {
			// 6a. If we're not merging from the UI/API then there are two ways we got here:
			//
			// We are changing a protected file, and we're not allowed to do that
			if changedProtectedfiles {
				ctx.refuseRef("refused_protected_file", http.StatusForbidden, "Branch %s is protected from changing file %s", branchName, protectedFilePath)
				return
			}

			// Allow commits that only touch unprotected files
			globs := protectBranch.GetUnprotectedFilePatterns()
			if len(globs) > 0 {
				unprotectedFilesOnly, err := pull_service.CheckUnprotectedFiles(ctx, gitRepo, branchName, oldCommitID, newCommitID, globs, ctx.env)
				if err != nil {
					ctx.failRef("Unable to check file protection for commits from %s to %s: %v", oldCommitID, newCommitID, err)
					return
				}
				if unprotectedFilesOnly {
					// Commit only touches unprotected files, this is allowed
					ctx.setRefOutcome("accepted_unprotected_files")
					return
				}
			}

			// Or we're simply not able to push to this protected branch
			if isForcePush {
				ctx.refuseRef("refused_protected_force_push", http.StatusForbidden, "Not allowed to force-push to protected branch %s", branchName)
				return
			}
			ctx.refuseRef("refused_protected_push", http.StatusForbidden, "Not allowed to push to protected branch %s", branchName)
			return
		}
		// 6b. Merge (from UI or API)

		// Get the PR, user and permissions for the user in the repository
		pr, err := issues_model.GetPullRequestByID(ctx, ctx.opts.PullRequestID)
		if err != nil {
			ctx.failRef("Unable to get PullRequest %d Error: %v", ctx.opts.PullRequestID, err)
			return
		}

		// Now check if the user is allowed to merge PRs for this repository
		// Note: we can use ctx.perm and ctx.user directly as they will have been loaded above
		allowedMerge, err := pull_service.IsUserAllowedToMerge(ctx, pr, ctx.Repo.Permission, ctx.Doer)
		if err != nil {
			ctx.failRef("Error calculating if allowed to merge: %v", err)
			return
		}

		if !allowedMerge {
			ctx.refuseRef("refused_merge_not_allowed", http.StatusForbidden, "Not allowed to push to protected branch %s", branchName)
			return
		}

		// If we can bypass branch protection we can ignore status checks, reviews and protected files
		isRepoAdmin := ctx.Repo.Permission.IsAdmin()
		canBypass := git_model.CanBypassBranchProtection(ctx, protectBranch, ctx.Doer, isRepoAdmin)
		ctx.setRefAttrs(
			attribute.Bool("actor_is_repo_admin", isRepoAdmin),
			attribute.Bool("rule_block_admin_merge_override", protectBranch.BlockAdminMergeOverride),
			attribute.Bool("rule_bypass_allowlist_enabled", protectBranch.EnableBypassAllowlist),
			attribute.Bool("protection_bypassed", canBypass),
		)
		if canBypass {
			ctx.setRefOutcome("accepted_bypass")
			return
		}

		// Now if we're not an admin - we can't overwrite protected files so fail now
		if changedProtectedfiles {
			ctx.refuseRef("refused_protected_file", http.StatusForbidden, "Branch %s is protected from changing file %s", branchName, protectedFilePath)
			return
		}

		ctx.setRefAttrs(attribute.Int64("pr_approvals_granted", issues_model.GetGrantedApprovalsCount(ctx, protectBranch, pr)))
		// Check all status checks and reviews are ok
		if err := pull_service.CheckPullBranchProtections(ctx, pr, true); err != nil {
			if errors.Is(err, pull_service.ErrNotReadyToMerge) {
				ctx.refuseRef("refused_not_ready", http.StatusForbidden, "Not allowed to push to protected branch %s and pr #%d is not ready to be merged: %s", branchName, ctx.opts.PullRequestID, err.Error())
				return
			}
			ctx.failRef("Unable to get status of pull request %d: %v", ctx.opts.PullRequestID, err)
			return
		}
		ctx.setRefOutcome("accepted_merge")
	}
}

func preReceiveTag(ctx *preReceiveContext, refFullName git.RefName) {
	if !ctx.assertCanWriteRef(refFullName) {
		return
	}

	tagName := refFullName.TagName()

	if ctx.protectedTags == nil {
		var err error
		ctx.protectedTags, err = git_model.GetProtectedTags(ctx, ctx.Repo.Repository.ID)
		if err != nil {
			ctx.failRef("Unable to get protected tags: %v", err)
			return
		}
		ctx.protectedTags = util.SliceNilAsEmpty(ctx.protectedTags)
	}
	ctx.setRefAttrs(attribute.Int("protected_tag_rule_count", len(ctx.protectedTags)))

	isAllowed, err := git_model.IsUserAllowedToControlTag(ctx, ctx.protectedTags, tagName, ctx.opts.UserID)
	if err != nil {
		ctx.failRef("unable to check allowed tags: %v", err)
		return
	}
	if !isAllowed {
		ctx.refuseRef("refused_protected_tag", http.StatusForbidden, "Tag %s is protected", tagName)
		return
	}
	ctx.setRefOutcome("accepted")
}

func preReceiveFor(ctx *preReceiveContext, refFullName git.RefName) {
	ctx.setRefAttrs(attribute.Bool("repo_is_empty", ctx.Repo.Repository.IsEmpty))
	if refused := assertCanCreatePullRequest(ctx.PrivateContext, ctx.opts); refused != "" {
		ctx.setRefOutcome(refused)
		return
	} else if ctx.Repo.Repository.IsEmpty {
		ctx.refuseRef("refused_empty_repo", http.StatusForbidden, "Can't create pull request for an empty repository.")
	} else if _, _, err := agit.GetAgitBranchInfo(ctx, ctx.Repo.Repository.ID, refFullName.ForBranchName()); err != nil {
		if errors.Is(err, util.ErrNotExist) {
			ctx.refuseRef("refused_unknown_agit_ref", http.StatusForbidden, "Unexpected ref: %s", refFullName)
		} else {
			ctx.failRef("Unable to get branch info for ref %s: %v", refFullName, err)
		}
	} else {
		ctx.setRefOutcome("accepted")
	}
}

func generateGitEnv(opts *private.HookOptions) (env []string) {
	env = os.Environ()
	if opts.GitAlternativeObjectDirectories != "" {
		env = append(env,
			private.GitAlternativeObjectDirectories+"="+opts.GitAlternativeObjectDirectories)
	}
	if opts.GitObjectDirectory != "" {
		env = append(env,
			private.GitObjectDirectory+"="+opts.GitObjectDirectory)
	}
	if opts.GitQuarantinePath != "" {
		env = append(env,
			private.GitQuarantinePath+"="+opts.GitQuarantinePath)
	}
	return env
}
