// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package actions

import (
	"context"

	"gitea.dev/models/perm"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unit"
	"gitea.dev/modules/logika"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// ComputeTaskTokenPermissions computes the effective permissions for a job token against the target repository.
// It uses the job's stored permissions (if any), then applies org/repo clamps and fork/cross-repo restrictions.
// Note: target repository access policy checks are enforced in GetActionsUserRepoPermission; this function only computes the job token's effective permission ceiling.
func ComputeTaskTokenPermissions(ctx context.Context, task *ActionTask, targetRepo *repo_model.Repository) (ret repo_model.ActionsTokenPermissions, err error) {
	_, span := logika.Tracer.Start(ctx, "actions_token_permissions", trace.WithAttributes(
		attribute.Int64("actions_task_id", task.ID),
		attribute.Int64("actions_task_repo_id", task.RepoID),
		attribute.Int64("actions_target_repo_id", targetRepo.ID),
		attribute.Bool("actions_task_fork_pull_request", task.IsForkPullRequest),
	))
	var configCeiling repo_model.ActionsTokenPermissions
	var jobDeclared, restricted bool
	defer func() {
		span.SetAttributes(
			attribute.Bool("actions_token_job_declared", jobDeclared),
			attribute.Bool("actions_token_restricted", restricted),
			attribute.Int("actions_token_write_unit_count", countWriteUnits(ret)),
			attribute.Int("actions_token_ceiling_write_unit_count", countWriteUnits(configCeiling)),
			attribute.Int("actions_token_access_beyond_read_count", countBeyondRead(ret)),
			attribute.Int("actions_token_code_access", int(ret.UnitAccessModes[unit.TypeCode])),
		)
		logika.Fail(span, err)
		span.End()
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
		jobDeclared = true
		jobDeclaredPerms = *task.Job.TokenPermissions
	} else if repoActionsCfg.OverrideOwnerConfig {
		jobDeclaredPerms = repoActionsCfg.GetDefaultTokenPermissions()
	} else {
		jobDeclaredPerms = ownerActionsCfg.GetDefaultTokenPermissions()
	}

	var effectivePerms repo_model.ActionsTokenPermissions
	if repoActionsCfg.OverrideOwnerConfig {
		configCeiling = repoActionsCfg.GetMaxTokenPermissions()
		effectivePerms = repoActionsCfg.ClampPermissions(jobDeclaredPerms)
	} else {
		configCeiling = ownerActionsCfg.GetMaxTokenPermissions()
		effectivePerms = ownerActionsCfg.ClampPermissions(jobDeclaredPerms)
	}

	// Cross-repository access and fork pull requests are strictly read-only for security.
	// This ensures a "task repo" cannot gain write access to other repositories via CrossRepoAccess settings.
	isSameRepo := task.Job.RepoID == targetRepo.ID
	restrictCrossRepoAccess := task.IsForkPullRequest || !isSameRepo
	restricted = restrictCrossRepoAccess
	span.SetAttributes(attribute.Bool("actions_token_same_repo", isSameRepo))
	if restrictCrossRepoAccess {
		effectivePerms = repo_model.ClampActionsTokenPermissions(effectivePerms, repo_model.MakeRestrictedPermissions())
	}

	return effectivePerms, nil
}

func countWriteUnits(p repo_model.ActionsTokenPermissions) int {
	n := 0
	for _, mode := range p.UnitAccessModes {
		if mode >= perm.AccessModeWrite {
			n++
		}
	}
	return n
}

// countBeyondRead counts the units the token may use past what a restricted token gets: any access to a unit but code, packages and releases.
func countBeyondRead(p repo_model.ActionsTokenPermissions) int {
	n := 0
	for ut, mode := range p.UnitAccessModes {
		if mode == perm.AccessModeNone {
			continue
		}
		if ut != unit.TypeCode && ut != unit.TypePackages && ut != unit.TypeReleases {
			n++
		}
	}
	return n
}
