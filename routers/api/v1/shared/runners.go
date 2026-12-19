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
)

// RegistrationToken is response related to registration token
// swagger:response RegistrationToken
type RegistrationToken struct {
	Token string `json:"token"`
}

func GetRegistrationToken(ctx *context.APIContext, ownerID, repoID int64) {
	span := utils.StartAPISpan(ctx, "api_shared_runner_registration_token", scopeAttrs(ctx, ownerID, repoID)...)
	defer span.End()

	token, err := actions_model.GetLatestRunnerToken(ctx, ownerID, repoID)
	span.LogAPIAttrs(attribute.Bool("runner_token_found", token != nil))
	if token != nil {
		span.LogAPIAttrs(attribute.Int64("runner_token_found_id", token.ID), attribute.Bool("runner_token_was_active", token.IsActive))
	}
	if errors.Is(err, util.ErrNotExist) || (token != nil && !token.IsActive) {
		token, err = actions_model.NewRunnerToken(ctx, ownerID, repoID)
	}
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	if stored, has, err := db.GetByID[actions_model.ActionRunnerToken](ctx, token.ID); err != nil {
		span.Fail(err)
	} else if has {
		span.LogAPIAttrs(attribute.Int64("runner_token_id", stored.ID), attribute.Int64("runner_token_owner_id", stored.OwnerID),
			attribute.Int64("runner_token_repo_id", stored.RepoID), attribute.Bool("runner_token_is_active", stored.IsActive))
	}

	ctx.JSON(http.StatusOK, RegistrationToken{Token: token.Token})
}

// ListRunners lists runners for api route validated ownerID and repoID
// ownerID == 0 and repoID == 0 means all runners including global runners, does not appear in sql where clause
// ownerID == 0 and repoID != 0 means all runners for the given repo
// ownerID != 0 and repoID == 0 means all runners for the given user/org
// ownerID != 0 and repoID != 0 undefined behavior
// Access rights are checked at the API route level
func ListRunners(ctx *context.APIContext, ownerID, repoID int64) {
	span := utils.StartAPISpan(ctx, "api_shared_list", append(scopeAttrs(ctx, ownerID, repoID), attribute.String("api_operation", "shared.ListRunners"))...)
	defer span.End()

	if ownerID != 0 && repoID != 0 {
		setting.PanicInDevOrTesting("ownerID and repoID should not be both set")
	}
	opts := &actions_model.FindRunnerOptions{
		OwnerID:     ownerID,
		RepoID:      repoID,
		ListOptions: utils.GetListOptions(ctx),
	}
	opts.IsDisabled = ctx.FormOptionalBool("disabled")
	runners, total, err := db.FindAndCount[actions_model.ActionRunner](ctx, opts)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	res := new(api.ActionRunnersResponse)
	res.TotalCount = total

	otherScope, mismatched := 0, 0
	res.Entries = make([]*api.ActionRunner, len(runners))
	for i, runner := range runners {
		if !runnerInScope(runner, ownerID, repoID) {
			otherScope++
		}
		if opts.IsDisabled.Has() && runner.IsDisabled != opts.IsDisabled.Value() {
			mismatched++
		}
		res.Entries[i] = convert.ToActionRunner(ctx, runner)
	}
	span.LogAPIAttrs(listAttrs(ctx, opts.PageSize, len(runners), total, otherScope, 0, mismatched)...)

	ctx.JSON(http.StatusOK, &res)
}

func getRunnerByID(ctx *context.APIContext, ownerID, repoID, runnerID int64) (*actions_model.ActionRunner, bool) {
	if ownerID != 0 && repoID != 0 {
		setting.PanicInDevOrTesting("ownerID and repoID should not be both set")
	}

	runner, err := actions_model.GetRunnerByID(ctx, runnerID)
	if err != nil {
		ctx.APIErrorAuto(err)
		return nil, false
	}
	utils.LogCurrentAPIAttrs(ctx, attribute.Int64("runner_id", runner.ID), attribute.Int64("runner_owner_id", runner.OwnerID), attribute.Int64("runner_repo_id", runner.RepoID))

	if !runner.EditableInContext(ownerID, repoID) {
		ctx.APIErrorNotFound("No permission to access this runner")
		return nil, false
	}
	return runner, true
}

func GetRunner(ctx *context.APIContext, ownerID, repoID, runnerID int64) {
	span := utils.StartAPISpan(ctx, "api_shared_runner_get", scopeAttrs(ctx, ownerID, repoID)...)
	defer span.End()

	if ownerID != 0 && repoID != 0 {
		setting.PanicInDevOrTesting("ownerID and repoID should not be both set")
	}
	runner, ok := getRunnerByID(ctx, ownerID, repoID, runnerID)
	if !ok {
		return
	}
	ctx.JSON(http.StatusOK, convert.ToActionRunner(ctx, runner))
}

func DeleteRunner(ctx *context.APIContext, ownerID, repoID, runnerID int64) {
	span := utils.StartAPISpan(ctx, "api_shared_runner_delete", scopeAttrs(ctx, ownerID, repoID)...)
	defer span.End()

	runner, ok := getRunnerByID(ctx, ownerID, repoID, runnerID)
	if !ok {
		return
	}

	err := actions_model.DeleteRunner(ctx, runner.ID)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	if exists, err := db.ExistByID[actions_model.ActionRunner](ctx, runner.ID); err != nil {
		span.Fail(err)
	} else {
		span.LogAPIAttrs(attribute.Bool("runner_exists_after", exists))
	}
	ctx.Status(http.StatusNoContent)
}

func UpdateRunner(ctx *context.APIContext, ownerID, repoID, runnerID int64) {
	span := utils.StartAPISpan(ctx, "api_shared_runner_update", scopeAttrs(ctx, ownerID, repoID)...)
	defer span.End()

	runner, ok := getRunnerByID(ctx, ownerID, repoID, runnerID)
	if !ok {
		return
	}

	form := web.GetForm[*api.EditActionRunnerOption](ctx)
	if form.Disabled == nil {
		ctx.APIError(http.StatusUnprocessableEntity, "[Disabled]: Required")
		return
	}
	span.LogAPIAttrs(attribute.Bool("runner_disabled_requested", *form.Disabled))

	if err := actions_model.SetRunnerDisabled(ctx, runner, *form.Disabled); err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	if stored, has, err := db.GetByID[actions_model.ActionRunner](ctx, runner.ID); err != nil {
		span.Fail(err)
	} else if has {
		span.LogAPIAttrs(attribute.Bool("runner_disabled_after", stored.IsDisabled))
	}

	GetRunner(ctx, ownerID, repoID, runnerID)
}

// runnerInScope is whether a runner is registered at the level asked for: any runner for the instance (0, 0).
func runnerInScope(r *actions_model.ActionRunner, ownerID, repoID int64) bool {
	switch {
	case repoID != 0:
		return r.RepoID == repoID
	case ownerID != 0:
		return r.OwnerID == ownerID
	}
	return true
}
