// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package shared

import (
	"errors"
	"net/http"

	actions_model "gitea.dev/models/actions"
	"gitea.dev/models/db"
	"gitea.dev/modules/setting"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/util"
	"gitea.dev/modules/web"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/context"
	"gitea.dev/services/convert"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// RegistrationToken is response related to registration token
// swagger:response RegistrationToken
type RegistrationToken struct {
	Token string `json:"token"`
}

func GetRegistrationToken(ctx *context.APIContext, ownerID, repoID int64) {
	span := startScoped(ctx, "api_runner_token", ownerID, repoID)
	defer utils.EndAction(ctx, span)
	token, err := actions_model.GetLatestRunnerToken(ctx, ownerID, repoID)
	created := false
	if errors.Is(err, util.ErrNotExist) || (token != nil && !token.IsActive) {
		token, err = actions_model.NewRunnerToken(ctx, ownerID, repoID)
		created = true
	}
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	span.SetAttributes(attribute.Bool("runner_token_created", created), attribute.Bool("runner_token_active", token.IsActive),
		attribute.Int64("runner_token_owner_id", token.OwnerID), attribute.Int64("runner_token_repo_id", token.RepoID),
		attribute.Int("runner_token_length", len(token.Token)))

	ctx.JSON(http.StatusOK, RegistrationToken{Token: token.Token})
}

// ListRunners lists runners for api route validated ownerID and repoID
// ownerID == 0 and repoID == 0 means all runners including global runners, does not appear in sql where clause
// ownerID == 0 and repoID != 0 means all runners for the given repo
// ownerID != 0 and repoID == 0 means all runners for the given user/org
// ownerID != 0 and repoID != 0 undefined behavior
// Access rights are checked at the API route level
func ListRunners(ctx *context.APIContext, ownerID, repoID int64) {
	if ownerID != 0 && repoID != 0 {
		setting.PanicInDevOrTesting("ownerID and repoID should not be both set")
	}
	opts := &actions_model.FindRunnerOptions{
		OwnerID:     ownerID,
		RepoID:      repoID,
		ListOptions: utils.GetListOptions(ctx),
	}
	opts.IsDisabled = ctx.FormOptionalBool("disabled")
	span := startScoped(ctx, "api_runner_list", ownerID, repoID,
		attribute.String("runner_filter_disabled_requested", ctx.FormString("disabled")))
	defer utils.EndAction(ctx, span)
	runners, total, err := db.FindAndCount[actions_model.ActionRunner](ctx, opts)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	outside, mismatched := 0, 0
	for _, r := range runners {
		if !r.EditableInContext(ownerID, repoID) {
			outside++
		}
		if opts.IsDisabled.Has() && r.IsDisabled != opts.IsDisabled.Value() {
			mismatched++
		}
	}
	span.SetAttributes(attribute.Int("runners_listed", len(runners)), attribute.Int64("runners_total", total),
		attribute.Int("runners_listed_outside_scope", outside), attribute.Int("runners_listed_violating_filter", mismatched))

	res := new(api.ActionRunnersResponse)
	res.TotalCount = total

	res.Entries = make([]*api.ActionRunner, len(runners))
	for i, runner := range runners {
		res.Entries[i] = convert.ToActionRunner(ctx, runner)
	}

	ctx.JSON(http.StatusOK, &res)
}

func getRunnerByID(ctx *context.APIContext, span trace.Span, ownerID, repoID, runnerID int64) (*actions_model.ActionRunner, bool) {
	if ownerID != 0 && repoID != 0 {
		setting.PanicInDevOrTesting("ownerID and repoID should not be both set")
	}

	runner, err := actions_model.GetRunnerByID(ctx, runnerID)
	if err != nil {
		ctx.APIErrorAuto(err)
		return nil, false
	}

	span.SetAttributes(attribute.Int64("runner_owner_id", runner.OwnerID), attribute.Int64("runner_repo_id", runner.RepoID))
	if !runner.EditableInContext(ownerID, repoID) {
		ctx.APIErrorNotFound("No permission to access this runner")
		return nil, false
	}
	return runner, true
}

// GetRunner get the runner for api route validated ownerID and repoID
// ownerID == 0 and repoID == 0 means any runner including global runners
// ownerID == 0 and repoID != 0 means any runner for the given repo
// ownerID != 0 and repoID == 0 means any runner for the given user/org
// ownerID != 0 and repoID != 0 undefined behavior
// Access rights are checked at the API route level
func GetRunner(ctx *context.APIContext, ownerID, repoID, runnerID int64) {
	if ownerID != 0 && repoID != 0 {
		setting.PanicInDevOrTesting("ownerID and repoID should not be both set")
	}
	span := startScoped(ctx, "api_runner_change", ownerID, repoID,
		attribute.String("runner_action", "get"), attribute.Int64("runner_id", runnerID))
	defer utils.EndAction(ctx, span)
	runner, ok := getRunnerByID(ctx, span, ownerID, repoID, runnerID)
	if !ok {
		return
	}
	ctx.JSON(http.StatusOK, convert.ToActionRunner(ctx, runner))
}

// DeleteRunner deletes the runner for api route validated ownerID and repoID
// ownerID == 0 and repoID == 0 means any runner including global runners
// ownerID == 0 and repoID != 0 means any runner for the given repo
// ownerID != 0 and repoID == 0 means any runner for the given user/org
// ownerID != 0 and repoID != 0 undefined behavior
// Access rights are checked at the API route level
func DeleteRunner(ctx *context.APIContext, ownerID, repoID, runnerID int64) {
	span := startScoped(ctx, "api_runner_change", ownerID, repoID,
		attribute.String("runner_action", "delete"), attribute.Int64("runner_id", runnerID))
	defer utils.EndAction(ctx, span)
	runner, ok := getRunnerByID(ctx, span, ownerID, repoID, runnerID)
	if !ok {
		return
	}

	err := actions_model.DeleteRunner(ctx, runner.ID)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	rowsAfter, countErr := db.GetEngine(ctx).ID(runner.ID).Count(new(actions_model.ActionRunner))
	if countErr == nil {
		span.SetAttributes(attribute.Int64("runner_rows_after", rowsAfter))
	}
	ctx.Status(http.StatusNoContent)
}

func UpdateRunner(ctx *context.APIContext, ownerID, repoID, runnerID int64) {
	span := startScoped(ctx, "api_runner_change", ownerID, repoID,
		attribute.String("runner_action", "update"), attribute.Int64("runner_id", runnerID))
	defer utils.EndAction(ctx, span)
	runner, ok := getRunnerByID(ctx, span, ownerID, repoID, runnerID)
	if !ok {
		return
	}

	form := web.GetForm[*api.EditActionRunnerOption](ctx)
	if form.Disabled == nil {
		ctx.APIError(http.StatusUnprocessableEntity, "[Disabled]: Required")
		return
	}
	span.SetAttributes(attribute.Bool("runner_disabled_requested", *form.Disabled))

	if err := actions_model.SetRunnerDisabled(ctx, runner, *form.Disabled); err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	if stored, getErr := actions_model.GetRunnerByID(ctx, runner.ID); getErr == nil {
		span.SetAttributes(attribute.Bool("runner_disabled_stored", stored.IsDisabled))
	}

	GetRunner(ctx, ownerID, repoID, runnerID)
}
