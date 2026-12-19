// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"strings"

	actions_model "gitea.dev/models/actions"
	"gitea.dev/models/db"
	repo_model "gitea.dev/models/repo"
	secret_model "gitea.dev/models/secret"
	"gitea.dev/models/unit"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
)

// logRunFound logs the Actions run a run handler acts on, as stored before it acts.
func logRunFound(span *utils.APISpan, run *actions_model.ActionRun) {
	span.LogAPIAttrs(attribute.Int64("run_id", run.ID), attribute.Int64("run_repo_id", run.RepoID), attribute.String("run_status_before", run.Status.String()),
		attribute.Int64("run_latest_attempt_id_before", run.LatestAttemptID), attribute.Bool("run_need_approval", run.NeedApproval),
		attribute.Int64("run_approved_by_before", run.ApprovedBy))
}

// logRunAfter reads the run back from the database after the handler acted, apart from what the service returned.
func logRunAfter(ctx *context.APIContext, span *utils.APISpan, runID int64) {
	run, has, err := db.GetByID[actions_model.ActionRun](ctx, runID)
	if err != nil {
		span.Fail(err)
		return
	}
	span.LogAPIAttrs(attribute.Bool("run_exists_after", has))
	if has {
		span.LogAPIAttrs(attribute.String("run_status_after", run.Status.String()), attribute.Int64("run_latest_attempt_id_after", run.LatestAttemptID),
			attribute.Int64("run_approved_by_after", run.ApprovedBy))
	}
}

// logArtifactFound logs the artifact an artifact handler looked up.
func logArtifactFound(ctx *context.APIContext, art *actions_model.ActionArtifact) {
	utils.LogCurrentAPIAttrs(ctx, attribute.Int64("artifact_id", art.ID), attribute.Int64("artifact_repo_id", art.RepoID),
		attribute.Int64("artifact_status_code", int64(art.Status)), attribute.Bool("artifact_is_v4", strings.Contains(art.ContentEncodingOrType, "/")))
}

// countRepoSecrets counts the repository's secrets named so, apart from the service's own lookup.
func countRepoSecrets(ctx *context.APIContext, name string) (int64, error) {
	return db.Count[secret_model.Secret](ctx, secret_model.FindSecretsOptions{RepoID: ctx.Repo.Repository.ID, Name: name})
}

// countRepoVariables counts the repository's variables named so, apart from the service's own lookup.
func countRepoVariables(ctx *context.APIContext, name string) (int64, error) {
	return db.Count[actions_model.ActionVariable](ctx, actions_model.FindVariablesOpts{RepoID: ctx.Repo.Repository.ID, Name: name})
}

// logStoredVariable reads the variable back after a write: how many carry the name and the length of the data stored.
func logStoredVariable(ctx *context.APIContext, span *utils.APISpan, name string) {
	vars, err := db.Find[actions_model.ActionVariable](ctx, actions_model.FindVariablesOpts{RepoID: ctx.Repo.Repository.ID, Name: name})
	if err != nil {
		span.Fail(err)
		return
	}
	span.LogAPIAttrs(attribute.Int64("variables_with_name_after", int64(len(vars))))
	if len(vars) == 1 {
		span.LogAPIAttrs(attribute.Int64("variable_data_length_after", int64(len(vars[0].Data))))
	}
}

// logWorkflowDisabled reads from the database whether the repository disables the workflow, apart from the handler's loaded units.
func logWorkflowDisabled(ctx *context.APIContext, span *utils.APISpan, workflowID string, after bool) {
	repo, err := repo_model.GetRepositoryByID(ctx, ctx.Repo.Repository.ID)
	if err != nil {
		span.Fail(err)
		return
	}
	cfgUnit, err := repo.GetUnit(ctx, unit.TypeActions)
	if err != nil {
		span.Fail(err)
		return
	}
	disabled := cfgUnit.ActionsConfig().IsWorkflowDisabled(workflowID)
	if after {
		span.LogAPIAttrs(attribute.Bool("workflow_disabled_after", disabled))
	} else {
		span.LogAPIAttrs(attribute.Bool("workflow_disabled_before", disabled))
	}
}

// artifactsOutsideFilter counts the listed artifacts that miss the repository, run, name or finalized-v4 filter asked for.
func artifactsOutsideFilter(arts []*actions_model.ActionArtifact, opts actions_model.FindArtifactsOptions) int {
	n := 0
	for _, a := range arts {
		finalized := (a.Status == actions_model.ArtifactStatusUploadConfirmed || a.Status == actions_model.ArtifactStatusExpired) && strings.Contains(a.ContentEncodingOrType, "/")
		if a.RepoID != opts.RepoID || (opts.RunID > 0 && a.RunID != opts.RunID) || (opts.ArtifactName != "" && a.ArtifactName != opts.ArtifactName) || !finalized {
			n++
		}
	}
	return n
}
