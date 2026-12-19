// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package actions

import (
	"errors"
	"net/http"

	actions_model "gitea.dev/models/actions"
	"gitea.dev/models/db"
	"gitea.dev/modules/log"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/templates"
	"gitea.dev/modules/web"
	shared_user "gitea.dev/routers/web/shared/user"
	"gitea.dev/routers/web/webop"
	actions_service "gitea.dev/services/actions"
	"gitea.dev/services/context"
	"gitea.dev/services/forms"

	"go.opentelemetry.io/otel/attribute"
)

const (
	tplRepoVariables  templates.TplName = "repo/settings/actions"
	tplOrgVariables   templates.TplName = "org/settings/actions"
	tplUserVariables  templates.TplName = "user/settings/actions"
	tplAdminVariables templates.TplName = "admin/actions"
)

type variablesCtx struct {
	OwnerID           int64
	RepoID            int64
	IsRepo            bool
	IsOrg             bool
	IsUser            bool
	IsGlobal          bool
	VariablesTemplate templates.TplName
	RedirectLink      string
}

func getVariablesCtx(ctx *context.Context) (*variablesCtx, error) {
	if ctx.Data["PageIsRepoSettings"] == true {
		return &variablesCtx{
			OwnerID:           0,
			RepoID:            ctx.Repo.Repository.ID,
			IsRepo:            true,
			VariablesTemplate: tplRepoVariables,
			RedirectLink:      ctx.Repo.RepoLink + "/settings/actions/variables",
		}, nil
	}

	if ctx.Data["PageIsOrgSettings"] == true {
		if _, err := shared_user.RenderUserOrgHeader(ctx); err != nil {
			ctx.ServerError("RenderUserOrgHeader", err)
			return nil, nil //nolint:nilnil // error is already handled by ctx.ServerError
		}
		return &variablesCtx{
			OwnerID:           ctx.ContextUser.ID,
			RepoID:            0,
			IsOrg:             true,
			VariablesTemplate: tplOrgVariables,
			RedirectLink:      ctx.Org.OrgLink + "/settings/actions/variables",
		}, nil
	}

	if ctx.Data["PageIsUserSettings"] == true {
		return &variablesCtx{
			OwnerID:           ctx.Doer.ID,
			RepoID:            0,
			IsUser:            true,
			VariablesTemplate: tplUserVariables,
			RedirectLink:      setting.AppSubURL + "/user/settings/actions/variables",
		}, nil
	}

	if ctx.Data["PageIsAdmin"] == true {
		return &variablesCtx{
			OwnerID:           0,
			RepoID:            0,
			IsGlobal:          true,
			VariablesTemplate: tplAdminVariables,
			RedirectLink:      setting.AppSubURL + "/-/admin/actions/variables",
		}, nil
	}

	return nil, errors.New("unable to set Variables context")
}

func Variables(ctx *context.Context) {
	ctx.Data["Title"] = ctx.Tr("actions.variables")
	ctx.Data["PageType"] = "variables"
	ctx.Data["PageIsSharedSettingsVariables"] = true

	vCtx, err := getVariablesCtx(ctx)
	if err != nil {
		ctx.ServerError("getVariablesCtx", err)
		return
	}

	variables, err := db.Find[actions_model.ActionVariable](ctx, actions_model.FindVariablesOpts{
		OwnerID: vCtx.OwnerID,
		RepoID:  vCtx.RepoID,
	})
	if err != nil {
		ctx.ServerError("FindVariables", err)
		return
	}
	ctx.Data["Variables"] = variables
	ctx.Data["DataMaxLength"] = actions_model.VariableDataMaxLength
	ctx.Data["DescriptionMaxLength"] = actions_model.VariableDescriptionMaxLength
	ctx.HTML(http.StatusOK, vCtx.VariablesTemplate)
}

func VariableCreate(ctx *context.Context) {
	op := webop.StartWebOp(ctx, "web_shared_write",
		attribute.String("shared_action", "variable_create"),
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin),
	)
	defer op.End()
	vCtx, err := getVariablesCtx(ctx)
	if err != nil {
		op.Fail(err)
		ctx.ServerError("getVariablesCtx", err)
		return
	}
	op.SetWebAttrs(attribute.Int64("scope_owner_id", vCtx.OwnerID), attribute.Int64("scope_repo_id", vCtx.RepoID))

	if ctx.HasError() { // form binding validation error
		op.Outcome("refused_form_invalid")
		ctx.JSONError(ctx.GetErrMsg())
		return
	}

	form := web.GetForm[*forms.EditVariableForm](ctx)

	v, err := actions_service.CreateVariable(ctx, vCtx.OwnerID, vCtx.RepoID, form.Name, form.Data, form.Description)
	if err != nil {
		op.Outcome("refused_invalid")
		op.Error(err)
		ctx.JSONErrorAuto(err)
		return
	}
	op.SetWebAttrs(attribute.Int64("item_id", v.ID), attribute.Int64("item_owner_id", v.OwnerID), attribute.Int64("item_repo_id", v.RepoID))
	op.Outcome("done")

	ctx.Flash.Success(ctx.Tr("actions.variables.creation.success", v.Name))
	ctx.JSONRedirect(vCtx.RedirectLink)
}

func VariableUpdate(ctx *context.Context) {
	op := webop.StartWebOp(ctx, "web_shared_write",
		attribute.String("shared_action", "variable_update"),
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin),
	)
	defer op.End()
	vCtx, err := getVariablesCtx(ctx)
	if err != nil {
		op.Fail(err)
		ctx.ServerError("getVariablesCtx", err)
		return
	}
	op.SetWebAttrs(attribute.Int64("scope_owner_id", vCtx.OwnerID), attribute.Int64("scope_repo_id", vCtx.RepoID))

	if ctx.HasError() { // form binding validation error
		op.Outcome("refused_form_invalid")
		ctx.JSONError(ctx.GetErrMsg())
		return
	}

	id := ctx.PathParamInt64("variable_id")
	op.SetWebAttrs(attribute.Int64("item_id", id))

	variable := findActionsVariable(ctx, id, vCtx)
	if ctx.Written() {
		op.Outcome("refused_not_found")
		return
	}
	op.SetWebAttrs(attribute.Int64("item_owner_id", variable.OwnerID), attribute.Int64("item_repo_id", variable.RepoID))

	form := web.GetForm[*forms.EditVariableForm](ctx)
	variable.Name = form.Name
	variable.Data = form.Data
	variable.Description = form.Description

	if _, err := actions_service.UpdateVariableNameData(ctx, variable); err != nil {
		op.Outcome("refused_invalid")
		op.Error(err)
		ctx.JSONErrorAuto(err)
		return
	}
	op.Outcome("done")
	ctx.Flash.Success(ctx.Tr("actions.variables.update.success"))
	ctx.JSONRedirect(vCtx.RedirectLink)
}

func findActionsVariable(ctx *context.Context, id int64, vCtx *variablesCtx) *actions_model.ActionVariable {
	opts := actions_model.FindVariablesOpts{
		IDs: []int64{id},
	}
	switch {
	case vCtx.IsRepo:
		opts.RepoID = vCtx.RepoID
		if opts.RepoID == 0 {
			panic("RepoID is 0")
		}
	case vCtx.IsOrg, vCtx.IsUser:
		opts.OwnerID = vCtx.OwnerID
		if opts.OwnerID == 0 {
			panic("OwnerID is 0")
		}
	case vCtx.IsGlobal:
		// do nothing
	default:
		panic("invalid actions variable")
	}

	got, err := actions_model.FindVariables(ctx, opts)
	if err != nil {
		ctx.ServerError("FindVariables", err)
		return nil
	} else if len(got) == 0 {
		ctx.NotFound(nil)
		return nil
	}
	return got[0]
}

func VariableDelete(ctx *context.Context) {
	op := webop.StartWebOp(ctx, "web_shared_write",
		attribute.String("shared_action", "variable_delete"),
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin),
	)
	defer op.End()
	vCtx, err := getVariablesCtx(ctx)
	if err != nil {
		op.Fail(err)
		ctx.ServerError("getVariablesCtx", err)
		return
	}
	op.SetWebAttrs(attribute.Int64("scope_owner_id", vCtx.OwnerID), attribute.Int64("scope_repo_id", vCtx.RepoID))

	id := ctx.PathParamInt64("variable_id")
	op.SetWebAttrs(attribute.Int64("item_id", id))

	variable := findActionsVariable(ctx, id, vCtx)
	if ctx.Written() {
		op.Outcome("refused_not_found")
		return
	}
	op.SetWebAttrs(attribute.Int64("item_owner_id", variable.OwnerID), attribute.Int64("item_repo_id", variable.RepoID))

	if err := actions_service.DeleteVariableByID(ctx, variable.ID); err != nil {
		op.Fail(err)
		log.Error("Delete variable [%d] failed: %v", id, err)
		ctx.JSONError(ctx.Tr("actions.variables.deletion.failed"))
		return
	}
	if left, err := actions_model.FindVariables(ctx, actions_model.FindVariablesOpts{IDs: []int64{variable.ID}}); err != nil {
		op.Error(err)
	} else {
		op.SetWebAttrs(attribute.Bool("item_exists_after", len(left) > 0))
	}
	op.Outcome("done")
	ctx.Flash.Success(ctx.Tr("actions.variables.deletion.success"))
	ctx.JSONRedirect(vCtx.RedirectLink)
}
