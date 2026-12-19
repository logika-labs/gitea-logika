// Copyright 2024 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package actions

import (
	"context"
	"errors"
	"fmt"

	"gitea.dev/actionslib/pkg/exprparser"
	"gitea.dev/actionslib/pkg/model"
	actions_model "gitea.dev/models/actions"
	audit_model "gitea.dev/models/audit"
	"gitea.dev/models/perm"
	access_model "gitea.dev/models/perm/access"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unit"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/actions"
	"gitea.dev/modules/actions/jobparser"
	"gitea.dev/modules/git"
	"gitea.dev/modules/reqctx"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/util"
	"gitea.dev/services/audit"
	gitea_context "gitea.dev/services/context"
	"gitea.dev/services/convert"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

func EnableOrDisableWorkflow(ctx *gitea_context.APIContext, workflowID string, isEnable bool) (err error) {
	_, span := tracer.Start(ctx, "actions_workflow_toggle", trace.WithAttributes(
		attribute.Int64("repo_id", ctx.Repo.Repository.ID),
		attribute.String("workflow_id", workflowID),
		attribute.Bool("workflow_enable_requested", isEnable),
	))
	if ctx.Doer != nil {
		span.SetAttributes(attribute.Int64("actor_id", ctx.Doer.ID))
	}
	outcome := "failed"
	defer func() {
		if errors.Is(err, util.ErrNotExist) {
			finishSpan(span, nil, "refused_workflow_missing")
			return
		}
		finishSpan(span, err, outcome)
	}()
	workflow, err := convert.GetActionWorkflow(ctx, ctx.Repo.GitRepo, ctx.Repo.Repository, workflowID)
	if err != nil {
		return err
	}

	cfgUnit := ctx.Repo.Repository.MustGetUnit(ctx, unit.TypeActions)
	cfg := cfgUnit.ActionsConfig()

	span.SetAttributes(attribute.Int64("workflows_disabled_before", int64(len(cfg.DisabledWorkflows))))
	if isEnable {
		cfg.EnableWorkflow(workflow.ID)
	} else {
		cfg.DisableWorkflow(workflow.ID)
	}

	if err := repo_model.UpdateRepoUnitConfig(ctx, cfgUnit); err != nil {
		return err
	}
	span.SetAttributes(
		attribute.Bool("workflow_disabled_after", cfg.IsWorkflowDisabled(workflow.ID)),
		attribute.Int64("workflows_disabled_after", int64(len(cfg.DisabledWorkflows))),
	)
	outcome = "done"

	RecordWorkflowToggle(ctx, ctx.Repo.Repository, workflow.ID, isEnable)
	return nil
}

// RecordWorkflowToggle writes the enable/disable audit event for a workflow.
func RecordWorkflowToggle(ctx context.Context, repo *repo_model.Repository, workflowID string, isEnable bool) {
	action := audit_model.ActionsWorkflowDisable
	if isEnable {
		action = audit_model.ActionsWorkflowEnable
	}
	audit.Record(ctx, action, repo, "workflow", workflowID)
}

// DispatchActionWorkflow manually triggers a workflow_dispatch run.
// scopedWorkflowSourceRepoID selects the workflow source: 0 means a repo-level workflow in this repo; a non-zero value is the source repo of a scoped workflow.
func DispatchActionWorkflow(ctx reqctx.RequestContext, doer *user_model.User, repo *repo_model.Repository, gitRepo *git.Repository, workflowID, ref string, scopedWorkflowSourceRepoID int64, processInputs func(model *model.WorkflowDispatch, inputs map[string]any) error) (runID int64, retErr error) {
	_, span := tracer.Start(ctx, "actions_workflow_dispatch", trace.WithAttributes(
		attribute.Int64("repo_id", repo.ID),
		attribute.Int64("actor_id", doer.ID),
		attribute.String("workflow_id", workflowID),
		attribute.String("event_ref", ref),
		attribute.Int64("workflow_repo_id", scopedWorkflowSourceRepoID),
	))
	defer func() {
		span.SetAttributes(attribute.Int64("run_id", runID))
		if runID > 0 {
			span.SetAttributes(attribute.Int64("run_workflow_repo_id", readRunWorkflowRepoID(ctx, span, runID)))
		}
		switch {
		case retErr == nil:
			finishSpan(span, nil, "dispatched")
		case errors.Is(retErr, util.ErrNotExist):
			finishSpan(span, nil, "refused_not_found")
		case errors.Is(retErr, util.ErrPermissionDenied):
			finishSpan(span, nil, "refused_disabled")
		case errors.Is(retErr, util.ErrInvalidArgument):
			finishSpan(span, nil, "refused_invalid")
		default:
			finishSpan(span, retErr, "failed")
		}
	}()
	if workflowID == "" {
		return 0, util.ErrorWrapTranslatable(
			util.NewNotExistErrorf("workflowID is empty"),
			"actions.workflow.not_found", workflowID,
		)
	}

	if ref == "" {
		return 0, util.ErrorWrapTranslatable(
			util.NewNotExistErrorf("ref is empty"),
			"form.target_ref_not_exist", ref,
		)
	}

	isScoped := scopedWorkflowSourceRepoID > 0
	span.SetAttributes(attribute.Bool("is_scoped_run", isScoped))

	cfgUnit := repo.MustGetUnit(ctx, unit.TypeActions)
	cfg := cfgUnit.ActionsConfig()
	var workflowDisabled bool
	if isScoped {
		var err error
		if workflowDisabled, err = actions_model.IsScopedWorkflowOptedOut(ctx, cfg, repo.OwnerID, scopedWorkflowSourceRepoID, workflowID); err != nil {
			return 0, err
		}
	} else {
		workflowDisabled = cfg.IsWorkflowDisabled(workflowID)
	}
	span.SetAttributes(attribute.Bool("workflow_disabled", workflowDisabled))
	if workflowDisabled {
		return 0, util.ErrorWrapTranslatable(
			util.NewPermissionDeniedErrorf("workflow is disabled"),
			"actions.workflow.disabled",
		)
	}

	// get target commit of run from specified ref
	refName := git.RefName(ref)
	var runTargetCommit *git.Commit
	var err error
	if refName.IsTag() {
		runTargetCommit, err = gitRepo.GetTagCommit(ctx, refName.TagName())
	} else if refName.IsBranch() {
		runTargetCommit, err = gitRepo.GetBranchCommit(ctx, refName.BranchName())
	} else {
		refName = git.RefNameFromBranch(ref)
		runTargetCommit, err = gitRepo.GetBranchCommit(ctx, ref)
	}
	if err != nil {
		return 0, util.ErrorWrapTranslatable(
			util.NewNotExistErrorf("ref %q doesn't exist", ref),
			"form.target_ref_not_exist", ref,
		)
	}

	run := &actions_model.ActionRun{
		Title:             runTargetCommit.MessageTitle(),
		RepoID:            repo.ID,
		Repo:              repo,
		OwnerID:           repo.OwnerID,
		WorkflowID:        workflowID,
		TriggerUserID:     doer.ID,
		TriggerUser:       doer,
		Ref:               string(refName),
		CommitSHA:         runTargetCommit.ID.String(),
		IsForkPullRequest: false,
		Event:             "workflow_dispatch",
		TriggerEvent:      "workflow_dispatch",
		Status:            actions_model.StatusWaiting,
		// local dispatch: own repo at the target commit; the scoped path overrides these below
		WorkflowRepoID:    repo.ID,
		WorkflowCommitSHA: runTargetCommit.ID.String(),
	}

	// resolve the workflow content and record its source on the run (scoped runs read from the source repo)
	span.SetAttributes(attribute.String("workflow_ref", run.Ref), attribute.String("workflow_commit_sha", runTargetCommit.ID.String()))
	content, err := resolveDispatchWorkflowContent(ctx, span, repo, gitRepo, runTargetCommit, workflowID, scopedWorkflowSourceRepoID, isScoped, run)
	if err != nil {
		return 0, err
	}

	if _, err := jobparser.ValidateWorkflowStatic(content); err != nil {
		return 0, util.ErrorWrapTranslatable(util.NewInvalidArgumentErrorf("invalid workflow %q: %v", workflowID, err), "actions.runs.invalid_workflow_helper", err.Error())
	}
	workflow, err := jobparser.ReadWorkflow(content)
	if err != nil {
		return 0, util.ErrorWrapTranslatable(util.NewInvalidArgumentErrorf("invalid workflow %q: %v", workflowID, err), "actions.runs.invalid_workflow_helper", err.Error())
	}
	// get inputs from post
	workflowDispatch := workflow.WorkflowDispatchConfig()
	if workflowDispatch == nil {
		return 0, util.ErrorWrapTranslatable(
			util.NewInvalidArgumentErrorf("workflow %q has no workflow_dispatch event trigger", workflowID),
			"actions.workflow.has_no_workflow_dispatch", workflowID,
		)
	}

	inputsWithDefaults := make(map[string]any)
	if err = processInputs(workflowDispatch, inputsWithDefaults); err != nil {
		return 0, err
	}
	coerceDispatchInputTypes(workflowDispatch, inputsWithDefaults)

	// ctx.Req.PostForm -> WorkflowDispatchPayload.Inputs -> ActionRun.EventPayload -> runner: ghc.Event
	// https://docs.github.com/en/actions/learn-github-actions/contexts#github-context
	// https://docs.github.com/en/webhooks/webhook-events-and-payloads#workflow_dispatch
	workflowDispatchPayload := &api.WorkflowDispatchPayload{
		Workflow:   workflowID,
		Ref:        ref,
		Repository: convert.ToRepo(ctx, repo, access_model.Permission{AccessMode: perm.AccessModeNone}),
		Inputs:     dispatchEventInputs(inputsWithDefaults),
		Sender:     convert.ToUserWithAccessMode(ctx, doer, perm.AccessModeNone),
	}

	var eventPayload []byte
	if eventPayload, err = workflowDispatchPayload.JSONPayload(); err != nil {
		return 0, fmt.Errorf("JSONPayload: %w", err)
	}
	run.EventPayload = string(eventPayload)

	// Insert the action run and its associated jobs into the database
	if err := PrepareRunAndInsert(ctx, content, run, inputsWithDefaults); err != nil {
		return 0, fmt.Errorf("PrepareRun: %w", err)
	}
	audit.RecordAs(ctx, doer, audit_model.ActionsWorkflowDispatch, repo,
		"workflow", workflowID, "ref", ref, "run_id", run.ID)
	return run.ID, nil
}

// coerceDispatchInputTypes types `inputs`, where boolean is the only non-string dispatch input type.
func coerceDispatchInputTypes(dispatch *model.WorkflowDispatch, inputs map[string]any) {
	for name, cfg := range dispatch.Inputs {
		if cfg.Type != "boolean" {
			continue
		}
		if s, ok := inputs[name].(string); ok {
			inputs[name] = util.ParseYamlBool(s)
		}
	}
}

// dispatchEventInputs stringifies the typed inputs for `github.event.inputs`.
func dispatchEventInputs(inputs map[string]any) map[string]any {
	eventInputs := make(map[string]any, len(inputs))
	for name, value := range inputs {
		eventInputs[name] = exprparser.CoerceToString(value)
	}
	return eventInputs
}

// resolveDispatchWorkflowContent returns the YAML for a dispatched workflow and records its source on the run.
//   - Repo-level: from the consumer's runTargetCommit.
//   - Scoped: from the source repo's default branch.
func resolveDispatchWorkflowContent(ctx reqctx.RequestContext, span trace.Span, repo *repo_model.Repository, gitRepo *git.Repository, runTargetCommit *git.Commit, workflowID string, sourceRepoID int64, isScoped bool, run *actions_model.ActionRun) ([]byte, error) {
	if isScoped {
		return resolveScopedDispatchContent(ctx, span, repo, sourceRepoID, workflowID, run)
	}

	_, entries, err := actions.ListWorkflows(ctx, gitRepo, runTargetCommit)
	if err != nil {
		return nil, err
	}
	span.SetAttributes(attribute.Int("workflows_listed", len(entries)))
	for _, e := range entries {
		if e.Name() == workflowID {
			return actions.GetContentFromEntry(ctx, gitRepo, e)
		}
	}
	return nil, util.ErrorWrapTranslatable(
		util.NewNotExistErrorf("workflow %q doesn't exist", workflowID),
		"actions.workflow.not_found", workflowID,
	)
}

func resolveScopedDispatchContent(ctx reqctx.RequestContext, span trace.Span, repo *repo_model.Repository, sourceRepoID int64, workflowID string, run *actions_model.ActionRun) ([]byte, error) {
	// the source must be an effective scoped source for this consumer repo
	effective, err := actions_model.IsScopedWorkflowSourceEffective(ctx, repo.OwnerID, sourceRepoID)
	if err != nil {
		return nil, err
	}
	span.SetAttributes(attribute.Bool("scoped_source_effective", effective))
	if !effective {
		return nil, util.ErrorWrapTranslatable(
			util.NewNotExistErrorf("scoped workflow source %d is not effective for this repository", sourceRepoID),
			"actions.workflow.not_found", workflowID,
		)
	}

	sourceRepo, err := repo_model.GetRepositoryByID(ctx, sourceRepoID)
	if err != nil {
		return nil, err
	}

	sha, parsed, err := LoadParsedScopedWorkflows(ctx, sourceRepo)
	if err != nil {
		return nil, err
	}
	span.SetAttributes(attribute.Int("workflows_listed", len(parsed)))
	for _, p := range parsed {
		if p.EntryName == workflowID {
			run.WorkflowRepoID = sourceRepo.ID
			run.WorkflowCommitSHA = sha
			run.IsScopedRun = true
			return p.Content, nil
		}
	}
	return nil, util.ErrorWrapTranslatable(
		util.NewNotExistErrorf("scoped workflow %q doesn't exist", workflowID),
		"actions.workflow.not_found", workflowID,
	)
}
