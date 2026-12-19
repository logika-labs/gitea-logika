// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"net/http"

	issues_model "gitea.dev/models/issues"
	"gitea.dev/models/perm"
	access_model "gitea.dev/models/perm/access"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unit"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/container"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/web"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/context"
	"gitea.dev/services/convert"
	issue_service "gitea.dev/services/issue"

	"go.opentelemetry.io/otel/attribute"
	"xorm.io/builder"
)

// AddIssueAssignees add assignees to an issue
func AddIssueAssignees(ctx *context.APIContext) {
	// swagger:operation POST /repos/{owner}/{repo}/issues/{index}/assignees issue issueAddAssignees
	// ---
	// summary: Add assignees to an issue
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
	//   required: true
	//   schema:
	//     "$ref": "#/definitions/IssueAssigneesOption"
	// responses:
	//   "201":
	//     "$ref": "#/responses/Issue"
	//   "400":
	//     "$ref": "#/responses/error"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "422":
	//     "$ref": "#/responses/validationError"
	span := utils.StartAPISpan(ctx, "api_repo_add_issue_assignees")
	defer span.End()

	opts := web.GetForm[*api.IssueAssigneesOption](ctx)
	updateIssueAssignees(ctx, *opts, true)
}

// DeleteIssueAssignees remove assignees from an issue
func DeleteIssueAssignees(ctx *context.APIContext) {
	// swagger:operation DELETE /repos/{owner}/{repo}/issues/{index}/assignees issue issueRemoveAssignees
	// ---
	// summary: Remove assignees from an issue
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
	//   required: true
	//   schema:
	//     "$ref": "#/definitions/IssueAssigneesOption"
	// responses:
	//   "200":
	//     "$ref": "#/responses/Issue"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "422":
	//     "$ref": "#/responses/validationError"
	span := utils.StartAPISpan(ctx, "api_repo_delete_issue_assignees")
	defer span.End()

	opts := web.GetForm[*api.IssueAssigneesOption](ctx)
	updateIssueAssignees(ctx, *opts, false)
}

// CheckIssueAssignee check if a user can be assigned to an issue
func CheckIssueAssignee(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/issues/{index}/assignees/{assignee} issue issueCheckAssignee
	// ---
	// summary: Check if a user can be assigned to an issue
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
	// - name: assignee
	//   in: path
	//   description: username of the user to check for being an assignee
	//   type: string
	//   required: true
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "400":
	//     "$ref": "#/responses/error"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_repo_check_issue_assignee")
	defer span.End()

	issue := getRepoIssueByIndexForDoer(ctx, ctx.PathParamInt64("index"))
	if issue == nil {
		return
	}

	if checkAssignableUser(ctx, ctx.PathParam("assignee"), ctx.Repo.Repository) {
		ctx.Status(http.StatusNoContent)
	}
}

// checkAssignableUser resolves assigneeName and verifies the user can be assigned to issues in repo.
// Returns true only when the user resolves AND is assignable; the caller is responsible for writing the 204.
// On any failure it writes the appropriate API response and returns false.
func checkAssignableUser(ctx *context.APIContext, assigneeName string, repo *repo_model.Repository) bool {
	assignee, err := user_model.GetUserByName(ctx, assigneeName)
	if err != nil {
		ctx.APIErrorAuto(err)
		return false
	}
	logAssigneeAccess(ctx, assignee, repo)

	canAssign, err := access_model.CanBeAssigned(ctx, assignee, repo)
	if err != nil {
		ctx.APIErrorAuto(err)
		return false
	}

	if !canAssign {
		utils.CurrentAPISpan(ctx).Outcome("refused_not_assignable")
		ctx.APIErrorNotFound()
		return false
	}

	return true
}

// logIssueAssignees counts the issue's stored assignees, and how many of the requested users are among them.
func logIssueAssignees(ctx *context.APIContext, issueID int64, requested []int64, after bool) {
	all := countRows(ctx, new(issues_model.IssueAssignees), builder.Eq{"issue_id": issueID})
	var present int64
	if len(requested) > 0 {
		present = countRows(ctx, new(issues_model.IssueAssignees), builder.Eq{"issue_id": issueID}.And(builder.In("assignee_id", requested)))
	}
	if after {
		utils.LogCurrentAPIAttrs(ctx, attribute.Int64("assignees_after", all), attribute.Int64("assignees_requested_after", present))
	} else {
		utils.LogCurrentAPIAttrs(ctx, attribute.Int64("assignees_before", all), attribute.Int64("assignees_requested_before", present))
	}
}

// logAssigneeAccess logs the candidate's own access to the repository, which decides whether issues can be assigned to them.
func logAssigneeAccess(ctx *context.APIContext, assignee *user_model.User, repo *repo_model.Repository) {
	utils.LogCurrentAPIAttrs(ctx, attribute.Int64("assignee_id", assignee.ID), attribute.Bool("assignee_is_org", assignee.IsOrganization()))
	if assignee.IsOrganization() {
		return
	}
	p, err := access_model.GetIndividualUserRepoPermission(ctx, repo, assignee)
	if err != nil {
		utils.CurrentAPISpan(ctx).Fail(err)
		return
	}
	maxMode := perm.AccessModeNone
	for _, u := range unit.AllRepoUnitTypes {
		maxMode = max(maxMode, p.UnitAccessMode(u))
	}
	utils.LogCurrentAPIAttrs(ctx, attribute.Int64("assignee_unit_access_mode_max", int64(maxMode)),
		attribute.Int64("assignee_pulls_access_mode", int64(p.UnitAccessMode(unit.TypePullRequests))))
}

func updateIssueAssignees(ctx *context.APIContext, opts api.IssueAssigneesOption, isAdd bool) {
	issue := getRepoIssueByIndexForDoer(ctx, ctx.PathParamInt64("index"))
	if issue == nil {
		return
	}

	if !ctx.Repo.Permission.CanWriteIssuesOrPulls(issue.IsPull) {
		utils.CurrentAPISpan(ctx).Outcome("refused_not_writer")
		ctx.Status(http.StatusForbidden)
		return
	}

	if err := issue.LoadAttributes(ctx); err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	utils.LogCurrentAPIAttrs(ctx, attribute.Int64("assignees_requested", int64(len(opts.Assignees))))
	assigneeIDs, err := user_model.GetUserIDsByNames(ctx, opts.Assignees, false)
	if err != nil {
		if user_model.IsErrUserNotExist(err) {
			utils.CurrentAPISpan(ctx).Outcome("refused_unknown_assignee")
			ctx.APIError(http.StatusUnprocessableEntity, err.Error())
			return
		}
		ctx.APIErrorAuto(err)
		return
	}
	requested := container.SetOf(assigneeIDs...).Values()
	utils.LogCurrentAPIAttrs(ctx, attribute.Int64("assignee_ids_requested", int64(len(requested))))
	logIssueAssignees(ctx, issue.ID, requested, false)

	if isAdd {
		err = issue_service.AddAssignees(ctx, issue, ctx.Doer, assigneeIDs)
	} else {
		err = issue_service.RemoveAssignees(ctx, issue, ctx.Doer, assigneeIDs)
	}

	if err != nil {
		ctx.APIErrorAuto(err)
		return
	}

	logIssueAssignees(ctx, issue.ID, requested, true)
	issue, err = issues_model.GetIssueByID(ctx, issue.ID)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	status := http.StatusOK
	if isAdd {
		status = http.StatusCreated
	}
	ctx.JSON(status, convert.ToAPIIssue(ctx, ctx.Doer, issue))
}
