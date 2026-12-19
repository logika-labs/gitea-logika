// Copyright 2020 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package org

import (
	"errors"

	"gitea.dev/models/db"
	issues_model "gitea.dev/models/issues"
	"gitea.dev/modules/label"
	repo_module "gitea.dev/modules/repository"
	"gitea.dev/modules/util"
	"gitea.dev/modules/web"
	shared_label "gitea.dev/routers/web/shared/label"
	"gitea.dev/services/context"
	"gitea.dev/services/forms"

	"go.opentelemetry.io/otel/attribute"
)

// RetrieveLabels find all the labels of an organization
func RetrieveLabels(ctx *context.Context) {
	labels, err := issues_model.GetLabelsByOrgID(ctx, ctx.Org.Organization.ID, ctx.FormString("sort"), db.ListOptions{})
	if err != nil {
		ctx.ServerError("RetrieveLabels.GetLabels", err)
		return
	}
	for _, l := range labels {
		l.CalOpenIssues()
	}
	ctx.Data["Labels"] = labels
	ctx.Data["NumLabels"] = len(labels)
	ctx.Data["SortType"] = ctx.FormString("sort")
}

// NewLabel create new label for organization
func NewLabel(ctx *context.Context) {
	op := startOrgWrite(ctx, "label_create")
	defer op.End()
	form := shared_label.GetLabelEditForm(ctx)
	if ctx.Written() {
		op.Outcome("refused_form_invalid")
		return
	}

	l := &issues_model.Label{
		OrgID:          ctx.Org.Organization.ID,
		Name:           form.Title,
		Exclusive:      form.Exclusive,
		Description:    form.Description,
		Color:          form.Color,
		ExclusiveOrder: form.ExclusiveOrder,
	}
	if err := issues_model.NewLabel(ctx, l); err != nil {
		op.Fail(err)
		ctx.ServerError("NewLabel", err)
		return
	}
	op.SetWebAttrs(attribute.Int64("label_id", l.ID))
	logLabelOwner(ctx, op, l.ID, "label_org_id_after")
	op.Outcome("done")
	ctx.JSONRedirect(ctx.Org.OrgLink + "/settings/labels")
}

// UpdateLabel update a label's name and color
func UpdateLabel(ctx *context.Context) {
	op := startOrgWrite(ctx, "label_edit")
	defer op.End()
	form := shared_label.GetLabelEditForm(ctx)
	if ctx.Written() {
		op.Outcome("refused_form_invalid")
		return
	}
	op.SetWebAttrs(attribute.Int64("label_id", form.ID))
	logLabelOwner(ctx, op, form.ID, "label_org_id")

	l, err := issues_model.GetLabelInOrgByID(ctx, ctx.Org.Organization.ID, form.ID)
	if errors.Is(err, util.ErrNotExist) {
		op.Outcome("refused_not_found")
		ctx.JSONErrorNotFound()
		return
	} else if err != nil {
		op.Fail(err)
		ctx.ServerError("GetLabelInOrgByID", err)
		return
	}

	l.Name = form.Title
	l.Exclusive = form.Exclusive
	l.ExclusiveOrder = form.ExclusiveOrder
	l.Description = form.Description
	l.Color = form.Color
	l.SetArchived(form.IsArchived)
	if err := issues_model.UpdateLabel(ctx, l); err != nil {
		op.Fail(err)
		ctx.ServerError("UpdateLabel", err)
		return
	}
	logLabelOwner(ctx, op, l.ID, "label_org_id_after")
	op.Outcome("done")
	ctx.JSONRedirect(ctx.Org.OrgLink + "/settings/labels")
}

// DeleteLabel delete a label
func DeleteLabel(ctx *context.Context) {
	labelID := ctx.FormInt64("id")
	op := startOrgWrite(ctx, "label_delete", attribute.Int64("label_id", labelID))
	defer op.End()
	ownerID, found := logLabelOwner(ctx, op, labelID, "label_org_id")
	if err := issues_model.DeleteOrgLabel(ctx, ctx.Org.Organization.ID, labelID); err != nil {
		op.Fail(err)
		ctx.Flash.Error("DeleteLabel: " + err.Error())
	} else {
		logLabelOwner(ctx, op, labelID, "label_exists_after")
		if found && ownerID == ctx.Org.Organization.ID {
			op.Outcome("done")
		} else {
			op.Outcome("skipped_not_found") // still flashed as deleted
		}
		ctx.Flash.Success(ctx.Tr("repo.issues.label_deletion_success"))
	}

	ctx.JSONRedirect(ctx.Org.OrgLink + "/settings/labels")
}

// InitializeLabels init labels for an organization
func InitializeLabels(ctx *context.Context) {
	form := web.GetForm[*forms.InitializeLabelsForm](ctx)
	op := startOrgWrite(ctx, "labels_initialize", attribute.String("label_template", form.TemplateName))
	defer op.End()
	if ctx.HasError() {
		op.Outcome("refused_form_invalid")
		ctx.Redirect(ctx.Org.OrgLink + "/labels")
		return
	}

	if err := repo_module.InitializeLabels(ctx, ctx.Org.Organization.ID, form.TemplateName, true); err != nil {
		if errTemplateLoad, ok := err.(label.ErrTemplateLoad); ok {
			op.Outcome("refused_template_load")
			ctx.Flash.Error(ctx.Tr("repo.issues.label_templates.fail_to_load_file", form.TemplateName, errTemplateLoad.OriginalError))
			ctx.Redirect(ctx.Org.OrgLink + "/settings/labels")
			return
		}
		op.Fail(err)
		ctx.ServerError("InitializeLabels", err)
		return
	}
	op.Outcome("done")
	ctx.Redirect(ctx.Org.OrgLink + "/settings/labels")
}
