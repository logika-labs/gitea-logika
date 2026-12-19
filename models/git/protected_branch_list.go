// Copyright 2022 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package git

import (
	"context"
	"sort"

	"gitea.dev/models/db"
	"gitea.dev/modules/glob"
	"gitea.dev/modules/log"
	"gitea.dev/modules/optional"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

type ProtectedBranchRules []*ProtectedBranch

func (rules ProtectedBranchRules) GetFirstMatched(branchName string) *ProtectedBranch {
	for _, rule := range rules {
		if rule.Match(branchName) {
			return rule
		}
	}
	return nil
}

func (rules ProtectedBranchRules) sort() {
	sort.Slice(rules, func(i, j int) bool {
		rules[i].loadGlob()
		rules[j].loadGlob()

		// if priority differ, use that to sort
		if rules[i].Priority != rules[j].Priority {
			return rules[i].Priority < rules[j].Priority
		}

		// now we sort the old way
		if rules[i].isPlainName != rules[j].isPlainName {
			return rules[i].isPlainName // plain name comes first, so plain name means "less"
		}
		return rules[i].CreatedUnix < rules[j].CreatedUnix
	})
}

// FindRepoProtectedBranchRules load all repository's protected rules
func FindRepoProtectedBranchRules(ctx context.Context, repoID int64) (ProtectedBranchRules, error) {
	var rules ProtectedBranchRules
	err := db.GetEngine(ctx).Where("repo_id = ?", repoID).Asc("created_unix").Find(&rules)
	if err != nil {
		return nil, err
	}
	rules.sort() // to make non-glob rules have higher priority, and for same glob/non-glob rules, first created rules have higher priority
	return rules, nil
}

// FindAllMatchedBranches find all matched branches
func FindAllMatchedBranches(ctx context.Context, repoID int64, ruleName string) (results []string, err error) {
	ctx, span := tracer.Start(ctx, "protected_rule_branches_match", trace.WithAttributes(
		attribute.Int64("repo_id", repoID),
		attribute.String("protected_rule_name", ruleName),
		attribute.Int64("repo_branches_counted", countSQL(ctx, "SELECT COUNT(*) FROM `branch` WHERE repo_id = ? AND is_deleted = ?", repoID, false)),
		attribute.Bool("rule_branch_exists", countSQL(ctx, "SELECT COUNT(*) FROM `branch` WHERE repo_id = ? AND name = ? AND is_deleted = ?", repoID, ruleName, false) > 0),
	))
	const pageSize = 100
	considered, pages := 0, 0
	outcome := "matched"
	defer func() {
		span.SetAttributes(
			attribute.Int("branch_page_size", pageSize),
			attribute.Int("branch_pages_read", pages),
			attribute.Int("branches_considered", considered),
			attribute.Int("branches_matched", len(results)),
		)
		endSpan(span, outcome, err)
	}()
	results = make([]string, 0, 10)
	rule, err := glob.Compile(ruleName)
	if err != nil {
		log.Debug("Failed to compile rule %s: %v", ruleName, err)
		outcome = "skipped_invalid_glob"
		return results, nil
	}

	for page := 1; ; page++ {
		branchNames, err := FindBranchNames(ctx, FindBranchOptions{
			ListOptions: db.ListOptions{
				PageSize: pageSize,
				Page:     page,
			},
			RepoID:          repoID,
			IsDeletedBranch: optional.Some(false),
		})
		if err != nil {
			return nil, err
		}
		pages, considered = page, considered+len(branchNames)
		for _, branch := range branchNames {
			if rule.Match(branch) {
				results = append(results, branch)
			}
		}
		if len(branchNames) < pageSize {
			break
		}
	}

	return results, nil
}

// GetFirstMatchProtectedBranchRule returns the first matched rules
func GetFirstMatchProtectedBranchRule(ctx context.Context, repoID int64, branchName string) (matched *ProtectedBranch, err error) {
	ctx, span := tracer.Start(ctx, "protected_branch_rule_match", trace.WithAttributes(
		attribute.Int64("repo_id", repoID),
		attribute.String("branch_name", branchName),
	))
	outcome := "failed"
	defer func() { endSpan(span, outcome, err) }()

	rules, err := FindRepoProtectedBranchRules(ctx, repoID)
	if err != nil {
		return nil, err
	}
	ruleNames := make([]string, 0, len(rules))
	for _, rule := range rules {
		ruleNames = append(ruleNames, rule.RuleName)
	}
	span.SetAttributes(
		attribute.StringSlice("protected_rule_names_considered", ruleNames),
		attribute.Int64("repo_protected_rules_counted", countSQL(ctx, "SELECT COUNT(*) FROM `protected_branch` WHERE repo_id = ?", repoID)),
	)
	matched = rules.GetFirstMatched(branchName)
	if matched == nil {
		outcome = "unmatched"
		return nil, nil //nolint:nilnil // no rule protects the branch
	}
	span.SetAttributes(
		attribute.Int64("protected_rule_id", matched.ID),
		attribute.String("protected_rule_name", matched.RuleName),
	)
	outcome = "matched"
	return matched, nil
}

// IsBranchProtected checks if branch is protected
func IsBranchProtected(ctx context.Context, repoID int64, branchName string) (bool, error) {
	rule, err := GetFirstMatchProtectedBranchRule(ctx, repoID, branchName)
	if err != nil {
		return false, err
	}
	return rule != nil, nil
}
