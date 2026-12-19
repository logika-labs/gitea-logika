// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package actions

import (
	"context"

	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unit"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// ComputeTaskTokenPermissions computes the effective permissions for a job token against the target repository.
// It uses the job's stored permissions (if any), then applies org/repo clamps and fork/cross-repo restrictions.
// Note: target repository access policy checks are enforced in GetActionsUserRepoPermission; this function only computes the job token's effective permission ceiling.
func ComputeTaskTokenPermissions(ctx context.Context, task *ActionTask, targetRepo *repo_model.Repository) (ret repo_model.ActionsTokenPermissions, err error) {
	ctx, span := tracer.Start(ctx, "actions_task_token_permissions", trace.WithAttributes(
		attribute.Int64("task_id", task.ID),
		attribute.Int64("repo_id", task.RepoID),
		attribute.Int64("target_repo_id", targetRepo.ID),
		attribute.Bool("task_is_fork_pr", task.IsForkPullRequest),
	))
	defer func() {
		if err == nil {
			span.SetAttributes(attribute.Int("token_effective_max_access", int(maxAccessMode(ret))))
		}
		endSpan(span, err, "done")
	}()
	if err := task.LoadJob(ctx); err != nil {
		return ret, err
	}
	if err := task.Job.LoadRepo(ctx); err != nil {
		return ret, err
	}
	runRepo := task.Job.Repo

	if err := runRepo.LoadOwner(ctx); err != nil {
		return ret, err
	}

	repoActionsCfg := runRepo.MustGetUnit(ctx, unit.TypeActions).ActionsConfig()
	ownerActionsCfg, err := GetOwnerActionsConfig(ctx, runRepo.OwnerID)
	if err != nil {
		return ret, err
	}

	var jobDeclaredPerms repo_model.ActionsTokenPermissions
	if task.Job.TokenPermissions != nil {
		jobDeclaredPerms = *task.Job.TokenPermissions
	} else if repoActionsCfg.OverrideOwnerConfig {
		jobDeclaredPerms = repoActionsCfg.GetDefaultTokenPermissions()
	} else {
		jobDeclaredPerms = ownerActionsCfg.GetDefaultTokenPermissions()
	}

	var effectivePerms repo_model.ActionsTokenPermissions
	if repoActionsCfg.OverrideOwnerConfig {
		effectivePerms = repoActionsCfg.ClampPermissions(jobDeclaredPerms)
		span.SetAttributes(attribute.Int("token_ceiling_max_access", int(maxAccessMode(repoActionsCfg.GetMaxTokenPermissions()))))
	} else {
		effectivePerms = ownerActionsCfg.ClampPermissions(jobDeclaredPerms)
		span.SetAttributes(attribute.Int("token_ceiling_max_access", int(maxAccessMode(ownerActionsCfg.GetMaxTokenPermissions()))))
	}
	span.SetAttributes(
		attribute.Int("token_declared_max_access", int(maxAccessMode(jobDeclaredPerms))),
		attribute.Int64("job_repo_id", task.Job.RepoID),
		attribute.Bool("repo_overrides_owner_config", repoActionsCfg.OverrideOwnerConfig),
	)

	// Cross-repository access and fork pull requests are strictly read-only for security.
	// This ensures a "task repo" cannot gain write access to other repositories via CrossRepoAccess settings.
	isSameRepo := task.Job.RepoID == targetRepo.ID
	restrictCrossRepoAccess := task.IsForkPullRequest || !isSameRepo
	if restrictCrossRepoAccess {
		effectivePerms = repo_model.ClampActionsTokenPermissions(effectivePerms, repo_model.MakeRestrictedPermissions())
	}

	return effectivePerms, nil
}
