// Copyright 2016 The Gogs Authors. All rights reserved.
// Copyright 2018 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"errors"
	"net/http"
	"reflect"

	issues_model "gitea.dev/models/issues"
	"gitea.dev/modules/container"
	"gitea.dev/modules/logikaplant"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/util"
	"gitea.dev/modules/web"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/context"
	"gitea.dev/services/convert"
	issue_service "gitea.dev/services/issue"

	"go.opentelemetry.io/otel/attribute"
	"xorm.io/builder"
)

// ListIssueLabels list all the labels of an issue
func ListIssueLabels(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/issues/{index}/labels issue issueGetLabels
	// ---
	// summary: Get an issue's labels
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repo
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repo
	//   type: string
	//   required: true
	// - name: index
	//   in: path
	//   description: index of the issue
	//   type: integer
	//   format: int64
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/LabelList"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_read", attribute.String("api_operation", "repo.ListIssueLabels"))
	defer span.End()

	issue := getRepoIssueByIndexForDoer(ctx, ctx.PathParamInt64("index"))
	if issue == nil {
		return
	}

	if err := issue.LoadAttributes(ctx); err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	ctx.JSON(http.StatusOK, convert.ToLabelList(issue.Labels, ctx.Repo.Repository, ctx.Repo.Owner))
}

// AddIssueLabels add labels for an issue
func AddIssueLabels(ctx *context.APIContext) {
	// swagger:operation POST /repos/{owner}/{repo}/issues/{index}/labels issue issueAddLabel
	// ---
	// summary: Add a label to an issue
	// consumes:
	// - application/json
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repo
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repo
	//   type: string
	//   required: true
	// - name: index
	//   in: path
	//   description: index of the issue
	//   type: integer
	//   format: int64
	//   required: true
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/IssueLabelsOption"
	// responses:
	//   "200":
	//     "$ref": "#/responses/LabelList"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "423":
	//     "$ref": "#/responses/repoArchivedError"
	span := utils.StartAPISpan(ctx, "api_repo_add_issue_labels")
	defer span.End()

	form := web.GetForm[*api.IssueLabelsOption](ctx)
	issue, labels, err := prepareForReplaceOrAdd(ctx, *form)
	if err != nil {
		return
	}

	if err = issue_service.AddLabels(ctx, issue, ctx.Doer, labels); err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	logIssueLabelsAfter(ctx, issue.ID, labels)

	labels, err = issues_model.GetLabelsByIssueID(ctx, issue.ID)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	ctx.JSON(http.StatusOK, convert.ToLabelList(labels, ctx.Repo.Repository, ctx.Repo.Owner))
}

// DeleteIssueLabel delete a label for an issue
func DeleteIssueLabel(ctx *context.APIContext) {
	// swagger:operation DELETE /repos/{owner}/{repo}/issues/{index}/labels/{id} issue issueRemoveLabel
	// ---
	// summary: Remove a label from an issue
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repo
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repo
	//   type: string
	//   required: true
	// - name: index
	//   in: path
	//   description: index of the issue
	//   type: integer
	//   format: int64
	//   required: true
	// - name: id
	//   in: path
	//   description: id of the label to remove
	//   type: integer
	//   format: int64
	//   required: true
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "422":
	//     "$ref": "#/responses/validationError"
	//   "423":
	//     "$ref": "#/responses/repoArchivedError"
	span := utils.StartAPISpan(ctx, "api_repo_delete_issue_label")
	defer span.End()

	issue := getRepoIssueByIndexForDoer(ctx, ctx.PathParamInt64("index"))
	if issue == nil {
		return
	}

	if !ctx.Repo.Permission.CanWriteIssuesOrPulls(issue.IsPull) {
		utils.CurrentAPISpan(ctx).Outcome("refused_not_writer")
		ctx.Status(http.StatusForbidden)
		return
	}
	logIssueLabelsBefore(ctx, issue.ID)

	// the label must belong to this repo (or its owning org); otherwise a foreign label ID
	// is rejected the same way as a nonexistent one, closing a cross-repo enumeration oracle
	labelID := ctx.PathParamInt64("id")
	span.LogAPIAttrs(attribute.Int64("label_id", labelID))
	label, err := issues_model.GetLabelInRepoOrOrgByID(ctx, ctx.Repo.Repository.ID, ctx.Repo.Owner.ID, ctx.Repo.Owner.IsOrganization(), labelID)
	if err != nil {
		ctx.APIErrorAuto(err)
		return
	}
	span.LogAPIAttrs(attribute.Int64("label_repo_id", label.RepoID), attribute.Int64("label_org_id", label.OrgID))

	if err := issue_service.RemoveLabel(ctx, issue, ctx.Doer, label); err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	logIssueLabelsAfter(ctx, issue.ID, []*issues_model.Label{label})

	ctx.Status(http.StatusNoContent)
}

// ReplaceIssueLabels replace labels for an issue
func ReplaceIssueLabels(ctx *context.APIContext) {
	// swagger:operation PUT /repos/{owner}/{repo}/issues/{index}/labels issue issueReplaceLabels
	// ---
	// summary: Replace an issue's labels
	// consumes:
	// - application/json
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repo
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repo
	//   type: string
	//   required: true
	// - name: index
	//   in: path
	//   description: index of the issue
	//   type: integer
	//   format: int64
	//   required: true
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/IssueLabelsOption"
	// responses:
	//   "200":
	//     "$ref": "#/responses/LabelList"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "423":
	//     "$ref": "#/responses/repoArchivedError"
	span := utils.StartAPISpan(ctx, "api_repo_replace_issue_labels")
	defer span.End()

	form := web.GetForm[*api.IssueLabelsOption](ctx)
	issue, labels, err := prepareForReplaceOrAdd(ctx, *form)
	if err != nil {
		return
	}

	if err := issue_service.ReplaceLabels(ctx, issue, ctx.Doer, labels); err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	logIssueLabelsAfter(ctx, issue.ID, labels)

	labels, err = issues_model.GetLabelsByIssueID(ctx, issue.ID)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	ctx.JSON(http.StatusOK, convert.ToLabelList(labels, ctx.Repo.Repository, ctx.Repo.Owner))
}

// ClearIssueLabels delete all the labels for an issue
func ClearIssueLabels(ctx *context.APIContext) {
	// swagger:operation DELETE /repos/{owner}/{repo}/issues/{index}/labels issue issueClearLabels
	// ---
	// summary: Remove all labels from an issue
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repo
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repo
	//   type: string
	//   required: true
	// - name: index
	//   in: path
	//   description: index of the issue
	//   type: integer
	//   format: int64
	//   required: true
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "423":
	//     "$ref": "#/responses/repoArchivedError"
	span := utils.StartAPISpan(ctx, "api_repo_clear_issue_labels")
	defer span.End()

	issue := getRepoIssueByIndexForDoer(ctx, ctx.PathParamInt64("index"))
	if issue == nil {
		return
	}

	if !ctx.Repo.Permission.CanWriteIssuesOrPulls(issue.IsPull) {
		utils.CurrentAPISpan(ctx).Outcome("refused_not_writer")
		ctx.Status(http.StatusForbidden)
		return
	}

	logIssueLabelsBefore(ctx, issue.ID)
	if err := issue_service.ClearLabels(ctx, issue, ctx.Doer); err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	logIssueLabelsAfter(ctx, issue.ID, nil)

	ctx.Status(http.StatusNoContent)
}

func prepareForReplaceOrAdd(ctx *context.APIContext, form api.IssueLabelsOption) (*issues_model.Issue, []*issues_model.Label, error) {
	issue := getRepoIssueByIndexForDoer(ctx, ctx.PathParamInt64("index"))
	if issue == nil {
		return nil, nil, errors.New("issue not found")
	}

	if !ctx.Repo.Permission.CanWriteIssuesOrPulls(issue.IsPull) {
		utils.CurrentAPISpan(ctx).Outcome("refused_not_writer")
		ctx.APIError(http.StatusForbidden, "write permission is required")
		return nil, nil, errors.New("permission denied")
	}
	utils.LogCurrentAPIAttrs(ctx, attribute.Int64("labels_requested", int64(len(form.Labels))))
	logIssueLabelsBefore(ctx, issue.ID)

	var (
		labelIDs   []int64
		labelNames []string
	)
	for _, label := range form.Labels {
		rv := reflect.ValueOf(label)
		switch rv.Kind() {
		case reflect.Float64:
			labelIDs = append(labelIDs, int64(rv.Float()))
		case reflect.String:
			labelNames = append(labelNames, rv.String())
		default:
			utils.CurrentAPISpan(ctx).Outcome("refused_invalid_label")
			ctx.APIError(http.StatusBadRequest, "a label must be an integer or a string")
			return nil, nil, errors.New("invalid label")
		}
	}
	if len(labelIDs) > 0 && len(labelNames) > 0 {
		utils.CurrentAPISpan(ctx).Outcome("refused_invalid_label")
		ctx.APIError(http.StatusBadRequest, "labels should be an array of strings or integers")
		return nil, nil, errors.New("invalid labels")
	}
	if len(labelNames) > 0 {
		repoLabelIDs, err := issues_model.GetLabelIDsInRepoByNames(ctx, ctx.Repo.Repository.ID, labelNames)
		if err != nil {
			ctx.APIErrorInternal(err)
			return nil, nil, err
		}
		labelIDs = append(labelIDs, repoLabelIDs...)
		if ctx.Repo.Owner.IsOrganization() {
			repoLabels, err := issues_model.GetLabelsByIDs(ctx, repoLabelIDs, "name")
			if err != nil {
				ctx.APIErrorInternal(err)
				return nil, nil, err
			}
			orgLabelNames := container.SetOf(labelNames...)
			if !logikaplant.Planted("label_twice") {
				for _, label := range repoLabels {
					orgLabelNames.Remove(label.Name)
				}
			}
			if len(orgLabelNames) > 0 {
				orgLabelIDs, err := issues_model.GetLabelIDsInOrgByNames(ctx, ctx.Repo.Owner.ID, orgLabelNames.Values())
				if err != nil {
					ctx.APIErrorInternal(err)
					return nil, nil, err
				}
				labelIDs = append(labelIDs, orgLabelIDs...)
			}
		}
	}

	labels, err := issues_model.GetLabelsByIDs(ctx, labelIDs, "id", "repo_id", "org_id", "name", "exclusive")
	if err != nil {
		ctx.APIErrorInternal(err)
		return nil, nil, err
	}
	inScope, exclusive := 0, 0
	for _, l := range labels {
		inScope += util.Iif(labelInRepoScope(ctx, l), 1, 0)
		exclusive += util.Iif(l.Exclusive, 1, 0)
	}
	utils.LogCurrentAPIAttrs(ctx, attribute.Int64("labels_resolved", int64(len(labels))), attribute.Int64("labels_requested_in_scope", int64(inScope)),
		attribute.Int64("labels_requested_exclusive", int64(exclusive)))

	return issue, labels, err
}

// labelInRepoScope is whether a label belongs to the repository in the URL or to its owner organization.
func labelInRepoScope(ctx *context.APIContext, l *issues_model.Label) bool {
	return (l.RepoID > 0 && l.RepoID == ctx.Repo.Repository.ID) || (l.OrgID > 0 && l.OrgID == ctx.Repo.Owner.ID)
}

// logIssueLabelsBefore counts the issue's stored labels before the change.
func logIssueLabelsBefore(ctx *context.APIContext, issueID int64) {
	utils.LogCurrentAPIAttrs(ctx, attribute.Int64("issue_labels_before", countRows(ctx, new(issues_model.IssueLabel), builder.Eq{"issue_id": issueID})))
}

// logIssueLabelsAfter reads the issue's labels back after the change: how many, how many belong elsewhere, and how many of the asked ones are on it.
func logIssueLabelsAfter(ctx *context.APIContext, issueID int64, asked []*issues_model.Label) {
	stored, err := issues_model.GetLabelsByIssueID(ctx, issueID)
	if err != nil {
		utils.CurrentAPISpan(ctx).Fail(err)
		return
	}
	askedIDs := container.Set[int64]{}
	for _, l := range asked {
		if labelInRepoScope(ctx, l) {
			askedIDs.Add(l.ID)
		}
	}
	var foreign, present, notAsked int64
	for _, l := range stored {
		foreign += util.Iif[int64](labelInRepoScope(ctx, l), 0, 1)
		if askedIDs.Contains(l.ID) {
			present++
		} else {
			notAsked++
		}
	}
	utils.LogCurrentAPIAttrs(ctx, attribute.Int64("issue_labels_after", int64(len(stored))), attribute.Int64("issue_labels_foreign_after", foreign),
		attribute.Int64("labels_requested_present_after", present), attribute.Int64("labels_after_not_requested", notAsked))
}
