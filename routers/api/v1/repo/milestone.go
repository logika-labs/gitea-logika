// Copyright 2016 The Gogs Authors. All rights reserved.
// Copyright 2020 The Gitea Authors.
// SPDX-License-Identifier: MIT

package repo

import (
	"net/http"
	"strconv"

	"gitea.dev/models/db"
	issues_model "gitea.dev/models/issues"
	"gitea.dev/modules/logika"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/web"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/routers/common"
	"gitea.dev/services/context"
	"gitea.dev/services/convert"

	"go.opentelemetry.io/otel/attribute"
)

// ListMilestones list milestones for a repository
func ListMilestones(ctx *context.APIContext) {
	span := utils.StartAction(ctx, "api_list", issueBase(ctx, attribute.String("api_list_name", "repo_milestones"))...)
	defer utils.EndAction(ctx, span)
	// swagger:operation GET /repos/{owner}/{repo}/milestones issue issueGetMilestonesList
	// ---
	// summary: Get all of a repository's opened milestones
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
	// - name: state
	//   in: query
	//   description: Milestone state, Recognized values are open, closed and all. Defaults to "open"
	//   type: string
	// - name: name
	//   in: query
	//   description: filter by milestone name
	//   type: string
	// - name: page
	//   in: query
	//   description: page number of results to return (1-based)
	//   type: integer
	// - name: limit
	//   in: query
	//   description: page size of results
	//   type: integer
	// responses:
	//   "200":
	//     "$ref": "#/responses/MilestoneList"
	//   "404":
	//     "$ref": "#/responses/notFound"

	isClosed := common.ParseIssueFilterStateIsClosed(ctx.FormString("state"))

	listOptions := utils.GetListOptions(ctx)
	milestones, total, err := db.FindAndCount[issues_model.Milestone](ctx, issues_model.FindMilestoneOptions{
		ListOptions: listOptions,
		RepoID:      ctx.Repo.Repository.ID,
		IsClosed:    isClosed,
		Name:        ctx.FormString("name"),
	})
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	apiMilestones := make([]*api.Milestone, len(milestones))
	for i := range milestones {
		apiMilestones[i] = convert.ToAPIMilestone(milestones[i])
	}

	span.SetAttributes(listFacts(len(apiMilestones), total, listOptions.PageSize, max(listOptions.Page, 1))...)
	if ctx.FormString("name") == "" {
		repo := ctx.Repo.Repository
		counter := int64(repo.NumMilestones)
		switch {
		case !isClosed.Has():
		case isClosed.Value():
			counter = int64(repo.NumClosedMilestones)
		default:
			counter = int64(repo.NumMilestones - repo.NumClosedMilestones)
		}
		span.SetAttributes(attribute.Int64("api_list_counter_total", counter))
	}
	ctx.SetTotalCountHeader(total)
	ctx.JSON(http.StatusOK, &apiMilestones)
}

// GetMilestone get a milestone for a repository by ID and if not available by name
func GetMilestone(ctx *context.APIContext) {
	span := utils.StartAction(ctx, "api_object_read", issueBase(ctx, attribute.String("api_object_kind", "milestone"))...)
	defer utils.EndAction(ctx, span)
	// swagger:operation GET /repos/{owner}/{repo}/milestones/{id} issue issueGetMilestone
	// ---
	// summary: Get a milestone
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
	// - name: id
	//   in: path
	//   description: the milestone to get, identified by ID and if not available by name
	//   type: string
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/Milestone"
	//   "404":
	//     "$ref": "#/responses/notFound"

	milestone := getMilestoneByIDOrName(ctx)
	if ctx.Written() {
		return
	}

	span.SetAttributes(attribute.Int64("api_object_id", milestone.ID), attribute.Int64("api_object_repo_id", milestone.RepoID))
	ctx.JSON(http.StatusOK, convert.ToAPIMilestone(milestone))
}

// CreateMilestone create a milestone for a repository
func CreateMilestone(ctx *context.APIContext) {
	span := utils.StartAction(ctx, "api_milestone_change", issueBase(ctx, attribute.String("api_milestone_action", "create"))...)
	defer utils.EndAction(ctx, span)
	// swagger:operation POST /repos/{owner}/{repo}/milestones issue issueCreateMilestone
	// ---
	// summary: Create a milestone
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
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/CreateMilestoneOption"
	// responses:
	//   "201":
	//     "$ref": "#/responses/Milestone"
	//   "404":
	//     "$ref": "#/responses/notFound"
	form := web.GetForm[*api.CreateMilestoneOption](ctx)

	span.SetAttributes(
		attribute.Int("api_milestone_title_length_requested", runeLen(form.Title)),
		attribute.String("api_milestone_state_requested", form.State),
		attribute.Bool("api_milestone_deadline_requested", form.Deadline != nil))
	var deadlineUnix int64
	if form.Deadline != nil {
		deadlineUnix = form.Deadline.Unix()
	}

	milestone := &issues_model.Milestone{
		RepoID:       ctx.Repo.Repository.ID,
		Name:         form.Title,
		Content:      form.Description,
		DeadlineUnix: timeutil.TimeStamp(deadlineUnix),
	}

	if form.State == "closed" {
		milestone.IsClosed = true
		milestone.ClosedDateUnix = timeutil.TimeStampNow()
	}

	if err := issues_model.NewMilestone(ctx, milestone); err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	span.SetAttributes(milestoneRowFacts(ctx, milestone.ID)...)
	ctx.JSON(http.StatusCreated, convert.ToAPIMilestone(milestone))
}

// EditMilestone modify a milestone for a repository by ID and if not available by name
func EditMilestone(ctx *context.APIContext) {
	span := utils.StartAction(ctx, "api_milestone_change", issueBase(ctx, attribute.String("api_milestone_action", "edit"))...)
	defer utils.EndAction(ctx, span)
	// swagger:operation PATCH /repos/{owner}/{repo}/milestones/{id} issue issueEditMilestone
	// ---
	// summary: Update a milestone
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
	// - name: id
	//   in: path
	//   description: the milestone to edit, identified by ID and if not available by name
	//   type: string
	//   required: true
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/EditMilestoneOption"
	// responses:
	//   "200":
	//     "$ref": "#/responses/Milestone"
	//   "404":
	//     "$ref": "#/responses/notFound"
	form := web.GetForm[*api.EditMilestoneOption](ctx)
	milestone := getMilestoneByIDOrName(ctx)
	if ctx.Written() {
		return
	}

	stateRequested := ""
	if form.State != nil {
		stateRequested = *form.State
	}
	span.SetAttributes(
		attribute.Int64("milestone_id", milestone.ID),
		attribute.Int("api_milestone_title_length_requested", runeLen(form.Title)),
		attribute.Int("api_milestone_title_length_before", runeLen(milestone.Name)),
		attribute.String("api_milestone_state_requested", stateRequested),
		attribute.Bool("api_milestone_closed_before", milestone.IsClosed),
		attribute.Bool("api_milestone_deadline_requested", form.Deadline.Has()),
		attribute.Int64("api_milestone_deadline_before", int64(milestone.DeadlineUnix)),
		attribute.Int("api_milestone_description_length_before", runeLen(milestone.Content)),
		attribute.Bool("api_milestone_description_requested", form.Description != nil))
	if len(form.Title) > 0 {
		milestone.Name = form.Title
	}
	if form.Description != nil {
		milestone.Content = *form.Description
	}
	if logika.Planted("milestone_due_wiped") && !form.Deadline.Has() {
		milestone.DeadlineUnix = 0
	} else if _, err := common.ApplyAPIDeadlineTimestamp(&milestone.DeadlineUnix, form.Deadline, nil); err != nil {
		ctx.APIErrorAuto(err)
		return
	}

	oldIsClosed := milestone.IsClosed
	if form.State != nil {
		milestone.IsClosed = *form.State == string(api.StateClosed)
	}

	if err := issues_model.UpdateMilestone(ctx, milestone, oldIsClosed); err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	span.SetAttributes(milestoneRowFacts(ctx, milestone.ID)...)
	ctx.JSON(http.StatusOK, convert.ToAPIMilestone(milestone))
}

// DeleteMilestone delete a milestone for a repository by ID and if not available by name
func DeleteMilestone(ctx *context.APIContext) {
	span := utils.StartAction(ctx, "api_milestone_change", issueBase(ctx, attribute.String("api_milestone_action", "delete"))...)
	defer utils.EndAction(ctx, span)
	// swagger:operation DELETE /repos/{owner}/{repo}/milestones/{id} issue issueDeleteMilestone
	// ---
	// summary: Delete a milestone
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
	// - name: id
	//   in: path
	//   description: the milestone to delete, identified by ID and if not available by name
	//   type: string
	//   required: true
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "404":
	//     "$ref": "#/responses/notFound"

	m := getMilestoneByIDOrName(ctx)
	if ctx.Written() {
		return
	}

	span.SetAttributes(attribute.Int64("milestone_id", m.ID), attribute.Int64("api_object_repo_id", m.RepoID))
	if err := issues_model.DeleteMilestoneByRepoID(ctx, ctx.Repo.Repository.ID, m.ID); err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	remaining := int64(0)
	if _, err := issues_model.GetMilestoneByRepoID(ctx, ctx.Repo.Repository.ID, m.ID); err == nil {
		remaining = 1
	}
	span.SetAttributes(attribute.Int64("milestone_rows_remaining", remaining))
	ctx.Status(http.StatusNoContent)
}

// getMilestoneByIDOrName get milestone by ID and if not available by name
func getMilestoneByIDOrName(ctx *context.APIContext) *issues_model.Milestone {
	mile := ctx.PathParam("id")
	mileID, _ := strconv.ParseInt(mile, 0, 64)

	if mileID != 0 {
		milestone, err := issues_model.GetMilestoneByRepoID(ctx, ctx.Repo.Repository.ID, mileID)
		if err == nil {
			return milestone
		} else if !issues_model.IsErrMilestoneNotExist(err) {
			ctx.APIErrorInternal(err)
			return nil
		}
	}

	milestone, err := issues_model.GetMilestoneByRepoIDANDName(ctx, ctx.Repo.Repository.ID, mile)
	if err != nil {
		if issues_model.IsErrMilestoneNotExist(err) {
			ctx.APIErrorNotFound()
			return nil
		}
		ctx.APIErrorInternal(err)
		return nil
	}

	return milestone
}
