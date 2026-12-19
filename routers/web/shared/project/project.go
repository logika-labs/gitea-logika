// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package project

import (
	"errors"

	issues_model "gitea.dev/models/issues"
	project_model "gitea.dev/models/project"
	"gitea.dev/modules/json"
	"gitea.dev/modules/web"
	"gitea.dev/routers/web/webop"
	"gitea.dev/services/context"
	"gitea.dev/services/forms"
	project_service "gitea.dev/services/projects"

	"go.opentelemetry.io/otel/attribute"
)

// startBoardOp opens the board change's event with the scope the route assigned, against which the project is judged.
func startBoardOp(ctx *context.Context, action string) *webop.Op {
	var scopeOwnerID, scopeRepoID int64
	if ctx.Repo != nil && ctx.Repo.Repository != nil {
		scopeRepoID = ctx.Repo.Repository.ID
	} else if ctx.ContextUser != nil {
		scopeOwnerID = ctx.ContextUser.ID
	}
	return webop.StartWebOp(ctx, "web_project_board_change",
		attribute.String("project_board_action", action),
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.Int64("scope_owner_id", scopeOwnerID),
		attribute.Int64("scope_repo_id", scopeRepoID),
	)
}

func setProjectAttrs(op *webop.Op, project *project_model.Project) {
	op.SetWebAttrs(attribute.Int64("project_id", project.ID), attribute.Int64("project_owner_id", project.OwnerID), attribute.Int64("project_repo_id", project.RepoID))
}

func setColumnAttrs(op *webop.Op, project *project_model.Project, column *project_model.Column) {
	setProjectAttrs(op, project)
	op.SetWebAttrs(attribute.Int64("column_id", column.ID), attribute.Int64("column_project_id", column.ProjectID))
}

// findProject loads the "id" path param, scoped to whichever owner the route assigned:
// anyone else's ID reads as not found. Write permission is enforced by the route.
func findProject(ctx *context.Context) *project_model.Project {
	var project *project_model.Project
	var err error
	if ctx.Repo != nil && ctx.Repo.Repository != nil {
		project, err = project_model.GetProjectForRepoByID(ctx, ctx.Repo.Repository.ID, ctx.PathParamInt64("id"))
	} else {
		project, err = project_model.GetProjectByIDAndOwner(ctx, ctx.PathParamInt64("id"), ctx.ContextUser.ID)
	}
	if err != nil {
		ctx.NotFoundOrServerError("GetProject", project_model.IsErrProjectNotExist, err)
		return nil
	}
	return project
}

func findColumn(ctx *context.Context) (*project_model.Project, *project_model.Column) {
	project := findProject(ctx)
	if ctx.Written() {
		return nil, nil
	}
	column, err := project_model.GetColumnByIDAndProjectID(ctx, ctx.PathParamInt64("columnID"), project.ID)
	if err != nil {
		ctx.NotFoundOrServerError("GetColumnByIDAndProjectID", project_model.IsErrProjectColumnNotExist, err)
		return nil, nil
	}
	return project, column
}

func MoveColumns(ctx *context.Context) {
	op := startBoardOp(ctx, "columns_move")
	defer op.End()
	project := findProject(ctx)
	if ctx.Written() {
		op.Outcome("refused_not_found")
		return
	}
	setProjectAttrs(op, project)

	type movedColumnsForm struct {
		Columns []struct {
			ColumnID int64 `json:"columnID"`
			Sorting  int64 `json:"sorting"`
		} `json:"columns"`
	}

	form := &movedColumnsForm{}
	if err := json.NewDecoder(ctx.Req.Body).Decode(&form); err != nil {
		op.Outcome("refused_form_invalid") // a malformed body from the client, though ServerError answers it 500
		ctx.ServerError("DecodeMovedColumnsForm", err)
		return
	}

	sortedColumnIDs := make(map[int64]int64)
	for _, column := range form.Columns {
		sortedColumnIDs[column.Sorting] = column.ColumnID
	}

	if err := project_model.MoveColumnsOnProject(ctx, project, sortedColumnIDs); err != nil {
		op.Fail(err)
		ctx.ServerError("MoveColumnsOnProject", err)
		return
	}
	op.Outcome("done")

	ctx.JSONOK()
}

func AddColumnToProjectPost(ctx *context.Context) {
	op := startBoardOp(ctx, "column_add")
	defer op.End()
	form := web.GetForm[*forms.EditProjectColumnForm](ctx)
	project := findProject(ctx)
	if ctx.Written() {
		op.Outcome("refused_not_found")
		return
	}
	setProjectAttrs(op, project)

	column := &project_model.Column{
		ProjectID: project.ID,
		Title:     form.Title,
		Color:     form.Color,
		CreatorID: ctx.Doer.ID,
	}
	if err := project_model.NewColumn(ctx, column); err != nil {
		op.Outcome("refused_invalid")
		op.Error(err)
		ctx.JSONErrorAuto(err)
		return
	}
	op.SetWebAttrs(attribute.Int64("column_id", column.ID), attribute.Int64("column_project_id", column.ProjectID))
	op.Outcome("done")

	ctx.JSONOK()
}

func EditProjectColumn(ctx *context.Context) {
	op := startBoardOp(ctx, "column_edit")
	defer op.End()
	form := web.GetForm[*forms.EditProjectColumnForm](ctx)
	project, column := findColumn(ctx)
	if ctx.Written() {
		op.Outcome("refused_not_found")
		return
	}
	setColumnAttrs(op, project, column)

	if form.Title != "" {
		column.Title = form.Title
	}
	column.Color = form.Color
	if form.Sorting != 0 {
		column.Sorting = form.Sorting
	}

	if err := project_model.UpdateColumn(ctx, column); err != nil {
		op.Outcome("refused_invalid")
		op.Error(err)
		ctx.JSONErrorAuto(err)
		return
	}
	op.Outcome("done")

	ctx.JSONOK()
}

func DeleteProjectColumn(ctx *context.Context) {
	op := startBoardOp(ctx, "column_delete")
	defer op.End()
	project, column := findColumn(ctx)
	if ctx.Written() {
		op.Outcome("refused_not_found")
		return
	}
	setColumnAttrs(op, project, column)

	if err := project_model.DeleteColumnByID(ctx, column.ID); err != nil {
		op.Fail(err)
		ctx.ServerError("DeleteProjectColumnByID", err)
		return
	}
	op.Outcome("done")

	ctx.JSONOK()
}

func SetDefaultProjectColumn(ctx *context.Context) {
	op := startBoardOp(ctx, "column_default")
	defer op.End()
	project, column := findColumn(ctx)
	if ctx.Written() {
		op.Outcome("refused_not_found")
		return
	}
	setColumnAttrs(op, project, column)

	if err := project_model.SetDefaultColumn(ctx, project.ID, column.ID); err != nil {
		op.Fail(err)
		ctx.ServerError("SetDefaultColumn", err)
		return
	}
	op.Outcome("done")

	ctx.JSONOK()
}

func MoveIssues(ctx *context.Context) {
	op := startBoardOp(ctx, "issues_move")
	defer op.End()
	project, column := findColumn(ctx)
	if ctx.Written() {
		op.Outcome("refused_not_found")
		return
	}
	setColumnAttrs(op, project, column)

	type movedIssuesForm struct {
		Issues []struct {
			IssueID int64 `json:"issueID"`
			Sorting int64 `json:"sorting"`
		} `json:"issues"`
	}

	form := &movedIssuesForm{}
	if err := json.NewDecoder(ctx.Req.Body).Decode(&form); err != nil {
		op.Outcome("refused_form_invalid") // a malformed body from the client, though ServerError answers it 500
		ctx.ServerError("DecodeMovedIssuesForm", err)
		return
	}
	op.SetWebAttrs(attribute.Int64("issues_requested", int64(len(form.Issues))))

	issueIDs := make([]int64, 0, len(form.Issues))
	sortedIssueIDs := make(map[int64]int64)
	for _, issue := range form.Issues {
		issueIDs = append(issueIDs, issue.IssueID)
		sortedIssueIDs[issue.Sorting] = issue.IssueID
	}
	movedIssues, err := issues_model.GetIssuesByIDs(ctx, issueIDs)
	if err != nil {
		if issues_model.IsErrIssueNotExist(err) {
			op.Outcome("refused_issues_missing")
		} else {
			op.Fail(err)
		}
		ctx.NotFoundOrServerError("GetIssueByID", issues_model.IsErrIssueNotExist, err)
		return
	}
	op.SetWebAttrs(attribute.Int64("issues_found", int64(len(movedIssues))))

	if len(movedIssues) != len(form.Issues) {
		op.Outcome("refused_issues_missing") // unknown ids from the client, though ServerError answers it 500
		ctx.ServerError("some issues do not exist", errors.New("some issues do not exist"))
		return
	}

	if _, err = movedIssues.LoadRepositories(ctx); err != nil {
		op.Fail(err)
		ctx.ServerError("LoadRepositories", err)
		return
	}
	var inScope int64
	for _, issue := range movedIssues {
		if (project.RepoID != 0 && issue.RepoID == project.RepoID) || (project.RepoID == 0 && issue.Repo.OwnerID == project.OwnerID) {
			inScope++
		}
	}
	op.SetWebAttrs(attribute.Int64("issues_in_project_scope", inScope))

	for _, issue := range movedIssues {
		if !project.CanBeAccessedByOwnerRepo(issue.Repo.OwnerID, issue.Repo) {
			op.Outcome("refused_issue_out_of_scope") // though ServerError answers it 500
			ctx.ServerError("Some issue's repoID is not equal to project's repoID", errors.New("Some issue's repoID is not equal to project's repoID"))
			return
		}
	}

	if err = project_service.MoveIssuesOnProjectColumn(ctx, ctx.Doer, column, sortedIssueIDs); err != nil {
		op.Fail(err)
		ctx.ServerError("MoveIssuesOnProjectColumn", err)
		return
	}
	op.Outcome("done")

	ctx.JSONOK()
}
