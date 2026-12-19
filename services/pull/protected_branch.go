// Copyright 2025 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package pull

import (
	"context"

	git_model "gitea.dev/models/git"
	repo_model "gitea.dev/models/repo"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

func CreateOrUpdateProtectedBranch(ctx context.Context, repo *repo_model.Repository,
	protectBranch *git_model.ProtectedBranch, whitelistOptions git_model.WhitelistOptions,
) (err error) {
	ctx, span := tracer.Start(ctx, "pull_protection_rule_apply", trace.WithAttributes(
		attribute.Int64("repo_id", repo.ID),
		attribute.Int64("protected_branch_rule_id", protectBranch.ID),
		attribute.String("rule_name", protectBranch.RuleName),
	))
	branchesMatched, branchesRechecked := 0, 0
	defer func() {
		if err != nil {
			failSpan(span, err)
		}
		span.SetAttributes(attribute.Int("branches_matched", branchesMatched), attribute.Int("branches_rechecked", branchesRechecked))
		span.End()
	}()
	err = git_model.UpdateProtectBranch(ctx, repo, protectBranch, whitelistOptions)
	if err != nil {
		return err
	}

	isPlainRule := !git_model.IsRuleNameSpecial(protectBranch.RuleName)
	var isBranchExist bool
	if isPlainRule {
		var errExist error
		isBranchExist, errExist = git_model.IsBranchExist(ctx, repo.ID, protectBranch.RuleName)
		if errExist != nil {
			failSpan(span, errExist)
		}
	}
	span.SetAttributes(attribute.Bool("rule_is_glob", !isPlainRule), attribute.Bool("rule_branch_exists", isBranchExist))

	if isBranchExist {
		branchesMatched = 1
		if err := CheckPRsForBaseBranch(ctx, repo, protectBranch.RuleName); err != nil {
			return err
		}
		branchesRechecked = 1
	} else {
		if !isPlainRule {
			// FIXME: since we only need to recheck files protected rules, we could improve this
			matchedBranches, err := git_model.FindAllMatchedBranches(ctx, repo.ID, protectBranch.RuleName)
			if err != nil {
				return err
			}
			branchesMatched = len(matchedBranches)
			for _, branchName := range matchedBranches {
				if err = CheckPRsForBaseBranch(ctx, repo, branchName); err != nil {
					return err
				}
				branchesRechecked++
			}
		}
	}

	return nil
}
