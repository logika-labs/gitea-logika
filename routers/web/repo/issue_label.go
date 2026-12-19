// Copyright 2017 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"errors"
	"net/http"

	"gitea.dev/models/db"
	issues_model "gitea.dev/models/issues"
	"gitea.dev/models/organization"
	"gitea.dev/models/unit"
	"gitea.dev/modules/label"
	repo_module "gitea.dev/modules/repository"
	"gitea.dev/modules/templates"
	"gitea.dev/modules/util"
	"gitea.dev/modules/web"
	"gitea.dev/routers/web/repo/repotrace"
	shared_label "gitea.dev/routers/web/shared/label"
	"gitea.dev/services/context"
	"gitea.dev/services/forms"
	issue_service "gitea.dev/services/issue"

	"go.opentelemetry.io/otel/attribute"
)

const (
	tplLabels templates.TplName = "repo/issue/labels"
)

// Labels render issue's labels page
func Labels(ctx *context.Context) {
	span := repotrace.StartPageView(ctx, "labels", unit.TypeIssues, unit.TypePullRequests)
	defer span.End()

	ctx.Data["Title"] = ctx.Tr("repo.labels")
	ctx.Data["PageIsIssueList"] = true
	ctx.Data["PageIsLabels"] = true
	ctx.Data["LabelTemplateFiles"] = repo_module.LabelTemplateFiles
	ctx.HTML(http.StatusOK, tplLabels)
}

// InitializeLabels init labels for a repository
func InitializeLabels(ctx *context.Context) {
	span := startTrackerWrite(ctx, "labels_initialize")
	defer span.End()

	form := web.GetForm[*forms.InitializeLabelsForm](ctx)
	if ctx.HasError() {
		ctx.Redirect(ctx.Repo.RepoLink + "/labels")
		return
	}

	if err := repo_module.InitializeLabels(ctx, ctx.Repo.Repository.ID, form.TemplateName, false); err != nil {
		if errTemplateLoad, ok := err.(label.ErrTemplateLoad); ok {
			ctx.Flash.Error(ctx.Tr("repo.issues.label_templates.fail_to_load_file", form.TemplateName, errTemplateLoad.OriginalError))
			ctx.Redirect(ctx.Repo.RepoLink + "/labels")
			return
		}
		ctx.ServerError("InitializeLabels", err)
		return
	}
	ctx.Redirect(ctx.Repo.RepoLink + "/labels")
}

// RetrieveLabelsForList find all the labels of a repository and organization, it is only used by "/labels" page to list all labels
func RetrieveLabelsForList(ctx *context.Context) {
	labels, err := issues_model.GetLabelsByRepoID(ctx, ctx.Repo.Repository.ID, ctx.FormString("sort"), db.ListOptions{})
	if err != nil {
		ctx.ServerError("RetrieveLabelsForList.GetLabels", err)
		return
	}

	for _, l := range labels {
		l.CalOpenIssues()
	}

	ctx.Data["Labels"] = labels

	if ctx.Repo.Owner.IsOrganization() {
		orgLabels, err := issues_model.GetLabelsByOrgID(ctx, ctx.Repo.Owner.ID, ctx.FormString("sort"), db.ListOptions{})
		if err != nil {
			ctx.ServerError("GetLabelsByOrgID", err)
			return
		}
		for _, l := range orgLabels {
			l.CalOpenOrgIssues(ctx, ctx.Repo.Repository.ID, l.ID)
		}
		ctx.Data["OrgLabels"] = orgLabels

		org, err := organization.GetOrgByName(ctx, ctx.Repo.Owner.LowerName)
		if err != nil {
			ctx.ServerError("GetOrgByName", err)
			return
		}
		if ctx.Doer != nil {
			ctx.Org.IsOwner, err = org.IsOwnedBy(ctx, ctx.Doer.ID)
			if err != nil {
				ctx.ServerError("org.IsOwnedBy", err)
				return
			}
			ctx.Org.OrgLink = org.AsUser().OrganisationLink()
			ctx.Data["IsOrganizationOwner"] = ctx.Org.IsOwner
			ctx.Data["OrganizationLink"] = ctx.Org.OrgLink
		}
	}
	ctx.Data["NumLabels"] = len(labels)
	ctx.Data["SortType"] = ctx.FormString("sort")
}

// NewLabel create new label for repository
func NewLabel(ctx *context.Context) {
	span := startTrackerWrite(ctx, "label_create")
	defer span.End()
	form := shared_label.GetLabelEditForm(ctx)
	if ctx.Written() {
		span.Refuse("invalid_form")
		return
	}

	l := &issues_model.Label{
		RepoID:         ctx.Repo.Repository.ID,
		Name:           form.Title,
		Exclusive:      form.Exclusive,
		ExclusiveOrder: form.ExclusiveOrder,
		Description:    form.Description,
		Color:          form.Color,
	}
	if err := issues_model.NewLabel(ctx, l); err != nil {
		span.Fail(err)
		ctx.ServerError("NewLabel", err)
		return
	}
	ctx.JSONRedirect(ctx.Repo.RepoLink + "/labels")
}

// UpdateLabel update a label's name and color
func UpdateLabel(ctx *context.Context) {
	span := startTrackerWrite(ctx, "label_update")
	defer span.End()
	form := shared_label.GetLabelEditForm(ctx)
	if ctx.Written() {
		span.Refuse("invalid_form")
		return
	}

	span.Span.SetAttributes(attribute.Int64("label_id", form.ID))
	l, err := issues_model.GetLabelInRepoByID(ctx, ctx.Repo.Repository.ID, form.ID)
	if errors.Is(err, util.ErrNotExist) {
		span.Refuse("not_found")
		ctx.JSONErrorNotFound()
		return
	} else if err != nil {
		span.Fail(err)
		ctx.ServerError("GetLabelInRepoByID", err)
		return
	}
	span.Span.SetAttributes(attribute.Int64("label_repo_id", l.RepoID), attribute.Int64("label_org_id", l.OrgID))

	l.Name = form.Title
	l.Exclusive = form.Exclusive
	l.ExclusiveOrder = form.ExclusiveOrder
	l.Description = form.Description
	l.Color = form.Color
	l.SetArchived(form.IsArchived)
	if err := issues_model.UpdateLabel(ctx, l); err != nil {
		span.Fail(err)
		ctx.ServerError("UpdateLabel", err)
		return
	}
	ctx.JSONRedirect(ctx.Repo.RepoLink + "/labels")
}

// DeleteLabel delete a label
func DeleteLabel(ctx *context.Context) {
	span := startTrackerWrite(ctx, "label_delete", attribute.Int64("label_id", ctx.FormInt64("id")))
	defer span.End()
	if err := issues_model.DeleteRepoLabel(ctx, ctx.Repo.Repository.ID, ctx.FormInt64("id")); err != nil {
		span.Fail(err)
		ctx.Flash.Error("DeleteLabel: " + err.Error())
	} else {
		ctx.Flash.Success(ctx.Tr("repo.issues.label_deletion_success"))
	}

	ctx.JSONRedirect(ctx.Repo.RepoLink + "/labels")
}

// UpdateIssueLabel change issue's labels
func UpdateIssueLabel(ctx *context.Context) {
	span := startIssueUpdate(ctx, "labels")
	defer span.End()
	issues := getActionIssues(ctx)
	if ctx.Written() {
		return
	}

	switch action := ctx.FormString("action"); action {
	case "clear":
		for _, issue := range issues {
			if err := issue_service.ClearLabels(ctx, issue, ctx.Doer); err != nil {
				span.Fail(err)
				ctx.ServerError("ClearLabels", err)
				return
			}
		}
	case "attach", "detach", "toggle", "toggle-alt":
		// scope the label to this repo (or its org) so a foreign label ID is 404, not an oracle
		labelID := ctx.FormInt64("id")
		span.Span.SetAttributes(attribute.Int64("label_id", labelID))
		label, err := issues_model.GetLabelInRepoOrOrgByID(ctx, ctx.Repo.Repository.ID, ctx.Repo.Owner.ID, ctx.Repo.Owner.IsOrganization(), labelID)
		if err != nil {
			if errors.Is(err, util.ErrNotExist) {
				ctx.HTTPError(http.StatusNotFound, "GetLabelByID")
			} else {
				span.Fail(err)
				ctx.ServerError("GetLabelByID", err)
			}
			return
		}
		span.Span.SetAttributes(attribute.Int64("label_repo_id", label.RepoID), attribute.Int64("label_org_id", label.OrgID))

		if action == "toggle" {
			// detach if any issues already have label, otherwise attach
			action = "attach"
			if label.ExclusiveScope() == "" {
				for _, issue := range issues {
					if issues_model.HasIssueLabel(ctx, issue.ID, label.ID) {
						action = "detach"
						break
					}
				}
			}
		} else if action == "toggle-alt" {
			// always detach with alt key pressed, to be able to remove
			// scoped labels
			action = "detach"
		}

		if action == "attach" {
			for _, issue := range issues {
				if err = issue_service.AddLabel(ctx, issue, ctx.Doer, label); err != nil {
					span.Fail(err)
					ctx.ServerError("AddLabel", err)
					return
				}
			}
		} else {
			for _, issue := range issues {
				if err = issue_service.RemoveLabel(ctx, issue, ctx.Doer, label); err != nil {
					span.Fail(err)
					ctx.ServerError("RemoveLabel", err)
					return
				}
			}
		}
	default:
		span.Refuse("invalid_action")
		ctx.JSONError("invalid action: " + action)
		return
	}

	ctx.JSONOK()
}
