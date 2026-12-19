// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"net/http"

	issues_model "gitea.dev/models/issues"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/context"
	"gitea.dev/services/convert"
	notify_service "gitea.dev/services/notify"

	"go.opentelemetry.io/otel/attribute"
	"xorm.io/builder"
)

// StartIssueStopwatch creates a stopwatch for the given issue.
func StartIssueStopwatch(ctx *context.APIContext) {
	// swagger:operation POST /repos/{owner}/{repo}/issues/{index}/stopwatch/start issue issueStartStopWatch
	// ---
	// summary: Start stopwatch on an issue.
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
	//   description: index of the issue to create the stopwatch on
	//   type: integer
	//   format: int64
	//   required: true
	// responses:
	//   "201":
	//     "$ref": "#/responses/empty"
	//   "403":
	//     description: Not repo writer, user does not have rights to toggle stopwatch
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "409":
	//     description: Cannot start a stopwatch again if it already exists
	span := utils.StartAPISpan(ctx, "api_repo_start_issue_stopwatch")
	defer span.End()

	issue := prepareIssueForStopwatch(ctx)
	if ctx.Written() {
		return
	}

	logIssueStopwatch(ctx, issue, false)
	if ok, err := issues_model.CreateIssueStopwatch(ctx, ctx.Doer, issue); err != nil {
		ctx.APIErrorInternal(err)
		return
	} else if !ok {
		span.Outcome("refused_stopwatch_exists")
		ctx.APIError(http.StatusConflict, "cannot start a stopwatch again if it already exists")
		return
	}
	logIssueStopwatch(ctx, issue, true)
	notify_service.StopwatchChanged(ctx, ctx.Doer)

	ctx.Status(http.StatusCreated)
}

// StopIssueStopwatch stops a stopwatch for the given issue.
func StopIssueStopwatch(ctx *context.APIContext) {
	// swagger:operation POST /repos/{owner}/{repo}/issues/{index}/stopwatch/stop issue issueStopStopWatch
	// ---
	// summary: Stop an issue's existing stopwatch.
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
	//   description: index of the issue to stop the stopwatch on
	//   type: integer
	//   format: int64
	//   required: true
	// responses:
	//   "201":
	//     "$ref": "#/responses/empty"
	//   "403":
	//     description: Not repo writer, user does not have rights to toggle stopwatch
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "409":
	//     description:  Cannot stop a non-existent stopwatch
	span := utils.StartAPISpan(ctx, "api_repo_stop_issue_stopwatch")
	defer span.End()

	issue := prepareIssueForStopwatch(ctx)
	if ctx.Written() {
		return
	}

	logIssueStopwatch(ctx, issue, false)
	logActorTrackedSeconds(ctx, issue, false)
	if ok, err := issues_model.FinishIssueStopwatch(ctx, ctx.Doer, issue); err != nil {
		ctx.APIErrorInternal(err)
		return
	} else if !ok {
		span.Outcome("refused_no_stopwatch")
		ctx.APIError(http.StatusConflict, "cannot stop a non-existent stopwatch")
		return
	}
	logIssueStopwatch(ctx, issue, true)
	logActorTrackedSeconds(ctx, issue, true)
	notify_service.StopwatchChanged(ctx, ctx.Doer)
	ctx.Status(http.StatusCreated)
}

// DeleteIssueStopwatch delete a specific stopwatch
func DeleteIssueStopwatch(ctx *context.APIContext) {
	// swagger:operation DELETE /repos/{owner}/{repo}/issues/{index}/stopwatch/delete issue issueDeleteStopWatch
	// ---
	// summary: Delete an issue's existing stopwatch.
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
	//   description: index of the issue to stop the stopwatch on
	//   type: integer
	//   format: int64
	//   required: true
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "403":
	//     description: Not repo writer, user does not have rights to toggle stopwatch
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "409":
	//     description:  Cannot cancel a non-existent stopwatch
	span := utils.StartAPISpan(ctx, "api_repo_delete_issue_stopwatch")
	defer span.End()

	issue := prepareIssueForStopwatch(ctx)
	if ctx.Written() {
		return
	}

	logIssueStopwatch(ctx, issue, false)
	logActorTrackedSeconds(ctx, issue, false)
	if ok, err := issues_model.CancelStopwatch(ctx, ctx.Doer, issue); err != nil {
		ctx.APIErrorInternal(err)
		return
	} else if !ok {
		span.Outcome("refused_no_stopwatch")
		ctx.APIError(http.StatusConflict, "cannot cancel a non-existent stopwatch")
		return
	}
	logIssueStopwatch(ctx, issue, true)
	logActorTrackedSeconds(ctx, issue, true)
	notify_service.StopwatchChanged(ctx, ctx.Doer)

	ctx.Status(http.StatusNoContent)
}

func prepareIssueForStopwatch(ctx *context.APIContext) *issues_model.Issue {
	issue := getRepoIssueByIndexForDoer(ctx, ctx.PathParamInt64("index"))
	if issue == nil {
		return nil
	}

	if !ctx.Repo.Permission.CanWriteIssuesOrPulls(issue.IsPull) {
		utils.CurrentAPISpan(ctx).Outcome("refused_not_writer")
		ctx.Status(http.StatusForbidden)
		return nil
	}

	logTimetrackerAccess(ctx, issue)
	if !ctx.Repo.CanUseTimetracker(ctx, issue, ctx.Doer) {
		utils.CurrentAPISpan(ctx).Outcome("refused_cannot_track")
		ctx.Status(http.StatusForbidden)
		return nil
	}
	return issue
}

// logIssueStopwatch counts the actor's stopwatches on the issue, apart from the stopwatch change.
func logIssueStopwatch(ctx *context.APIContext, issue *issues_model.Issue, after bool) {
	n := countRows(ctx, new(issues_model.Stopwatch), builder.Eq{"issue_id": issue.ID, "user_id": ctx.Doer.ID})
	if after {
		utils.LogCurrentAPIAttrs(ctx, attribute.Int64("issue_stopwatches_after", n))
	} else {
		utils.LogCurrentAPIAttrs(ctx, attribute.Int64("issue_stopwatches_before", n))
	}
}

// logTimetrackerAccess logs what the repository's time tracking policy compares for the actor.
func logTimetrackerAccess(ctx *context.APIContext, issue *issues_model.Issue) {
	isAssignee := countRows(ctx, new(issues_model.IssueAssignees), builder.Eq{"issue_id": issue.ID, "assignee_id": ctx.Doer.ID}) > 0
	utils.LogCurrentAPIAttrs(ctx, attribute.Bool("timetracker_enabled", ctx.Repo.Repository.IsTimetrackerEnabled(ctx)),
		attribute.Bool("timetracking_contributors_only", ctx.Repo.Repository.AllowOnlyContributorsToTrackTime(ctx)),
		attribute.Bool("actor_is_assignee", isAssignee))
}

// GetStopwatches get all stopwatches
func GetStopwatches(ctx *context.APIContext) {
	// swagger:operation GET /user/stopwatches user userGetStopWatches
	// ---
	// summary: Get list of all existing stopwatches
	// parameters:
	// - name: page
	//   in: query
	//   description: page number of results to return (1-based)
	//   type: integer
	// - name: limit
	//   in: query
	//   description: page size of results
	//   type: integer
	// consumes:
	// - application/json
	// produces:
	// - application/json
	// responses:
	//   "200":
	//     "$ref": "#/responses/StopWatchList"
	span := utils.StartAPISpan(ctx, "api_read", attribute.String("api_operation", "repo.GetStopwatches"))
	defer span.End()

	sws, err := issues_model.GetUserStopwatches(ctx, ctx.Doer.ID, utils.GetListOptions(ctx))
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	count, err := issues_model.CountUserStopwatches(ctx, ctx.Doer.ID)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	apiSWs, err := convert.ToStopWatches(ctx, ctx.Doer, sws)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	ctx.SetTotalCountHeader(count)
	ctx.JSON(http.StatusOK, apiSWs)
}
