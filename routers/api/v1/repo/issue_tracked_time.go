// Copyright 2017 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"net/http"
	"time"

	"gitea.dev/models/db"
	issues_model "gitea.dev/models/issues"
	access_model "gitea.dev/models/perm/access"
	"gitea.dev/models/unit"
	user_model "gitea.dev/models/user"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/util"
	"gitea.dev/modules/web"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/context"
	"gitea.dev/services/convert"

	"go.opentelemetry.io/otel/attribute"
	"xorm.io/builder"
)

// ListTrackedTimes list all the tracked times of an issue
func ListTrackedTimes(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/issues/{index}/times issue issueTrackedTimes
	// ---
	// summary: List an issue's tracked times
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
	// - name: user
	//   in: query
	//   description: optional filter by user (available for issue managers)
	//   type: string
	// - name: since
	//   in: query
	//   description: Only show times updated after the given time. This is a timestamp in RFC 3339 format
	//   type: string
	//   format: date-time
	// - name: before
	//   in: query
	//   description: Only show times updated before the given time. This is a timestamp in RFC 3339 format
	//   type: string
	//   format: date-time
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
	//     "$ref": "#/responses/TrackedTimeList"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_repo_list_tracked_times")
	defer span.End()

	span.LogAPIAttrs(attribute.Bool("timetracker_enabled", ctx.Repo.Repository.IsTimetrackerEnabled(ctx)))
	if !ctx.Repo.Repository.IsTimetrackerEnabled(ctx) {
		span.Outcome("refused_timetracker_disabled")
		ctx.APIErrorNotFound("timetracker is disabled")
		return
	}
	issue := getRepoIssueByIndexForDoer(ctx, ctx.PathParamInt64("index"))
	if issue == nil {
		return
	}

	opts := &issues_model.FindTrackedTimesOptions{
		ListOptions:  utils.GetListOptions(ctx),
		RepositoryID: ctx.Repo.Repository.ID,
		IssueID:      issue.ID,
	}

	qUser := ctx.FormTrim("user")
	if qUser != "" {
		user, err := user_model.GetUserByName(ctx, qUser)
		if user_model.IsErrUserNotExist(err) {
			ctx.APIError(http.StatusNotFound, err.Error())
			return
		} else if err != nil {
			ctx.APIErrorInternal(err)
			return
		}
		opts.UserID = user.ID
	}

	var err error
	if opts.CreatedBeforeUnix, opts.CreatedAfterUnix, err = context.GetQueryBeforeSince(ctx.Base); err != nil {
		ctx.APIError(http.StatusUnprocessableEntity, err.Error())
		return
	}

	span.LogAPIAttrs(attribute.Int64("tracked_time_user_filter_id", opts.UserID), attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin),
		attribute.Int64("issues_access_mode", int64(ctx.Repo.Permission.UnitAccessMode(unit.TypeIssues))))
	cantSetUser := !ctx.Doer.IsAdmin &&
		opts.UserID != ctx.Doer.ID &&
		!ctx.IsUserRepoWriter([]unit.Type{unit.TypeIssues})

	if cantSetUser {
		if opts.UserID == 0 {
			opts.UserID = ctx.Doer.ID
		} else {
			span.Outcome("refused_other_user_filter")
			ctx.APIError(http.StatusForbidden, "query by user not allowed; not enough rights")
			return
		}
	}

	count, err := issues_model.CountTrackedTimes(ctx, opts)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	trackedTimes, err := issues_model.GetTrackedTimes(ctx, opts)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	if err = trackedTimes.LoadAttributes(ctx); err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	found := len(trackedTimes)
	trackedTimes, err = filterTrackedTimesByAccess(ctx, trackedTimes)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	logListedTrackedTimes(ctx, trackedTimes, opts)
	span.LogAPIAttrs(attribute.Int64("tracked_times_found", int64(found)), attribute.Int64("listed_total", count))

	ctx.SetTotalCountHeader(count)
	ctx.JSON(http.StatusOK, convert.ToTrackedTimeList(ctx, ctx.Doer, trackedTimes))
}

// logActorTrackedSeconds sums the actor's undeleted time on the issue, apart from the change.
func logActorTrackedSeconds(ctx *context.APIContext, issue *issues_model.Issue, after bool) {
	seconds, err := db.GetEngine(ctx).Where(builder.Eq{"issue_id": issue.ID, "user_id": ctx.Doer.ID, "deleted": false}).SumInt(new(issues_model.TrackedTime), "time")
	if err != nil {
		utils.CurrentAPISpan(ctx).Fail(err)
		return
	}
	if after {
		utils.LogCurrentAPIAttrs(ctx, attribute.Int64("tracked_seconds_after", seconds))
	} else {
		utils.LogCurrentAPIAttrs(ctx, attribute.Int64("tracked_seconds_before", seconds))
	}
}

// logListedTrackedTimes logs what a tracked time list answered, counted from the entries it returns rather than from the query's filter.
func logListedTrackedTimes(ctx *context.APIContext, times issues_model.TrackedTimeList, opts *issues_model.FindTrackedTimesOptions) {
	var otherUser, otherIssue, otherRepo, deleted, notActor int64
	for _, t := range times {
		otherUser += util.Iif[int64](t.UserID != opts.UserID, 1, 0)
		otherIssue += util.Iif[int64](t.IssueID != opts.IssueID, 1, 0)
		otherRepo += util.Iif[int64](t.Issue == nil || t.Issue.RepoID != opts.RepositoryID, 1, 0)
		deleted += util.Iif[int64](t.Deleted, 1, 0)
		notActor += util.Iif[int64](t.UserID != ctx.Doer.ID, 1, 0)
	}
	utils.LogCurrentAPIAttrs(ctx, attribute.Int64("listed_count", int64(len(times))), attribute.Int64("listed_not_actor_count", notActor),
		attribute.Int64("listed_deleted_count", deleted), attribute.Int64("tracked_time_user_filter_applied", opts.UserID))
	if opts.UserID > 0 {
		utils.LogCurrentAPIAttrs(ctx, attribute.Int64("listed_other_user_count", otherUser))
	}
	if opts.IssueID > 0 {
		utils.LogCurrentAPIAttrs(ctx, attribute.Int64("listed_other_issue_count", otherIssue))
	}
	if opts.RepositoryID > 0 {
		utils.LogCurrentAPIAttrs(ctx, attribute.Int64("listed_other_repo_count", otherRepo))
	}
}

func filterTrackedTimesByAccess(ctx *context.APIContext, trackedTimes issues_model.TrackedTimeList) (issues_model.TrackedTimeList, error) {
	filtered := make(issues_model.TrackedTimeList, 0, len(trackedTimes))
	for _, trackedTime := range trackedTimes {
		if trackedTime.Issue == nil || trackedTime.Issue.Repo == nil {
			continue
		}
		permission, err := access_model.GetIndividualUserRepoPermission(ctx, trackedTime.Issue.Repo, ctx.Doer)
		if err != nil {
			return nil, err
		}
		if permission.HasAnyUnitAccessOrPublicAccess() {
			filtered = append(filtered, trackedTime)
		}
	}
	return filtered, nil
}

// AddTime add time manual to the given issue
func AddTime(ctx *context.APIContext) {
	// swagger:operation Post /repos/{owner}/{repo}/issues/{index}/times issue issueAddTime
	// ---
	// summary: Add tracked time to a issue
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
	//     "$ref": "#/definitions/AddTimeOption"
	// responses:
	//   "200":
	//     "$ref": "#/responses/TrackedTime"
	//   "400":
	//     "$ref": "#/responses/error"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_repo_add_time")
	defer span.End()

	form := web.GetForm[*api.AddTimeOption](ctx)
	issue := getRepoIssueByIndexForDoer(ctx, ctx.PathParamInt64("index"))
	if issue == nil {
		return
	}

	logTimetrackerAccess(ctx, issue)
	logActorRepoAccess(ctx)
	if !ctx.Repo.CanUseTimetracker(ctx, issue, ctx.Doer) {
		if !ctx.Repo.Repository.IsTimetrackerEnabled(ctx) {
			span.Outcome("refused_timetracker_disabled")
			ctx.APIError(http.StatusBadRequest, "time tracking disabled")
			return
		}
		span.Outcome("refused_cannot_track")
		ctx.Status(http.StatusForbidden)
		return
	}

	span.LogAPIAttrs(attribute.Int64("tracked_seconds_requested", form.Time), attribute.Bool("tracked_time_other_user_requested", form.User != "" && form.User != ctx.Doer.Name))
	user := ctx.Doer
	if form.User != "" {
		if (ctx.IsUserRepoAdmin() && ctx.Doer.Name != form.User) || ctx.Doer.IsAdmin {
			// allow only RepoAdmin, Admin and User to add time
			var err error
			user, err = user_model.GetUserByName(ctx, form.User)
			if err != nil {
				ctx.APIErrorAuto(err)
				return
			}
		}
	}

	created := time.Time{}
	if !form.Created.IsZero() {
		created = form.Created
	}

	trackedTime, err := issues_model.AddTime(ctx, user, issue, form.Time, created)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	if err = trackedTime.LoadAttributes(ctx); err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	if stored, err := issues_model.GetTrackedTimeByID(ctx, issue.ID, trackedTime.ID); err != nil {
		span.Fail(err)
	} else {
		span.LogAPIAttrs(attribute.Int64("tracked_time_id", stored.ID), attribute.Int64("tracked_time_user_id_after", stored.UserID),
			attribute.Int64("tracked_time_issue_id_after", stored.IssueID), attribute.Int64("tracked_time_seconds_after", stored.Time))
	}
	ctx.JSON(http.StatusOK, convert.ToTrackedTime(ctx, user, trackedTime))
}

// ResetIssueTime reset time manual to the given issue
func ResetIssueTime(ctx *context.APIContext) {
	// swagger:operation Delete /repos/{owner}/{repo}/issues/{index}/times issue issueResetTime
	// ---
	// summary: Reset a tracked time of an issue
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
	//   description: index of the issue to add tracked time to
	//   type: integer
	//   format: int64
	//   required: true
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "400":
	//     "$ref": "#/responses/error"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_repo_reset_issue_time")
	defer span.End()

	issue := getRepoIssueByIndexForDoer(ctx, ctx.PathParamInt64("index"))
	if issue == nil {
		return
	}

	logTimetrackerAccess(ctx, issue)
	if !ctx.Repo.CanUseTimetracker(ctx, issue, ctx.Doer) {
		if !ctx.Repo.Repository.IsTimetrackerEnabled(ctx) {
			span.Outcome("refused_timetracker_disabled")
			ctx.JSON(http.StatusBadRequest, struct{ Message string }{Message: "time tracking disabled"})
			return
		}
		span.Outcome("refused_cannot_track")
		ctx.Status(http.StatusForbidden)
		return
	}

	logActorTrackedSeconds(ctx, issue, false)
	err := issues_model.DeleteIssueUserTimes(ctx, issue, ctx.Doer)
	if err != nil {
		if db.IsErrNotExist(err) {
			span.Outcome("refused_no_tracked_time")
			ctx.APIError(http.StatusNotFound, err.Error())
		} else {
			ctx.APIErrorInternal(err)
		}
		return
	}
	logActorTrackedSeconds(ctx, issue, true)
	ctx.Status(http.StatusNoContent)
}

// DeleteTime delete a specific time by id
func DeleteTime(ctx *context.APIContext) {
	// swagger:operation Delete /repos/{owner}/{repo}/issues/{index}/times/{id} issue issueDeleteTime
	// ---
	// summary: Delete specific tracked time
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
	// - name: id
	//   in: path
	//   description: id of time to delete
	//   type: integer
	//   format: int64
	//   required: true
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "400":
	//     "$ref": "#/responses/error"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_repo_delete_time")
	defer span.End()

	issue := getRepoIssueByIndexForDoer(ctx, ctx.PathParamInt64("index"))
	if issue == nil {
		return
	}

	logTimetrackerAccess(ctx, issue)
	if !ctx.Repo.CanUseTimetracker(ctx, issue, ctx.Doer) {
		if !ctx.Repo.Repository.IsTimetrackerEnabled(ctx) {
			span.Outcome("refused_timetracker_disabled")
			ctx.JSON(http.StatusBadRequest, struct{ Message string }{Message: "time tracking disabled"})
			return
		}
		span.Outcome("refused_cannot_track")
		ctx.Status(http.StatusForbidden)
		return
	}

	time, err := issues_model.GetTrackedTimeByID(ctx, issue.ID, ctx.PathParamInt64("id"))
	if err != nil {
		ctx.APIErrorAuto(err)
		return
	}
	span.LogAPIAttrs(attribute.Int64("tracked_time_id", time.ID), attribute.Int64("tracked_time_user_id", time.UserID),
		attribute.Bool("tracked_time_deleted_before", time.Deleted), attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin))
	if time.Deleted {
		span.Outcome("refused_already_deleted")
		ctx.APIErrorNotFound("tracked time was already deleted")
		return
	}

	if !ctx.Doer.IsAdmin && time.UserID != ctx.Doer.ID {
		// Only Admin and User itself can delete their time
		span.Outcome("refused_not_owner")
		ctx.Status(http.StatusForbidden)
		return
	}

	err = issues_model.DeleteTime(ctx, time)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	if stored, err := issues_model.GetTrackedTimeByID(ctx, issue.ID, time.ID); err != nil {
		span.Fail(err)
	} else {
		span.LogAPIAttrs(attribute.Bool("tracked_time_deleted_after", stored.Deleted))
	}
	ctx.Status(http.StatusNoContent)
}

// ListTrackedTimesByUser  lists all tracked times of the user
func ListTrackedTimesByUser(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/times/{user} repository userTrackedTimes
	// ---
	// summary: List a user's tracked times in a repo
	// deprecated: true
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
	// - name: user
	//   in: path
	//   description: username of the user whose tracked times are to be listed
	//   type: string
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/TrackedTimeList"
	//   "400":
	//     "$ref": "#/responses/error"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_repo_list_user_tracked_times")
	defer span.End()

	span.LogAPIAttrs(attribute.Bool("timetracker_enabled", ctx.Repo.Repository.IsTimetrackerEnabled(ctx)))
	if !ctx.Repo.Repository.IsTimetrackerEnabled(ctx) {
		span.Outcome("refused_timetracker_disabled")
		ctx.APIError(http.StatusBadRequest, "time tracking disabled")
		return
	}
	user, err := user_model.GetUserByName(ctx, ctx.PathParam("timetrackingusername"))
	if err != nil {
		ctx.APIErrorAuto(err)
		return
	}
	if user == nil {
		ctx.APIErrorNotFound()
		return
	}

	span.LogAPIAttrs(attribute.Int64("tracked_time_user_filter_id", user.ID), attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin),
		attribute.Int64("repo_access_mode", int64(ctx.Repo.Permission.AccessMode)))
	if !ctx.IsUserRepoAdmin() && !ctx.Doer.IsAdmin && ctx.Doer.ID != user.ID {
		span.Outcome("refused_other_user_filter")
		ctx.APIError(http.StatusForbidden, "query by user not allowed; not enough rights")
		return
	}

	opts := &issues_model.FindTrackedTimesOptions{
		UserID:       user.ID,
		RepositoryID: ctx.Repo.Repository.ID,
	}

	trackedTimes, err := issues_model.GetTrackedTimes(ctx, opts)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	if err = trackedTimes.LoadAttributes(ctx); err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	logListedTrackedTimes(ctx, trackedTimes, opts)
	ctx.JSON(http.StatusOK, convert.ToTrackedTimeList(ctx, ctx.Doer, trackedTimes))
}

// ListTrackedTimesByRepository lists all tracked times of the repository
func ListTrackedTimesByRepository(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/times repository repoTrackedTimes
	// ---
	// summary: List a repo's tracked times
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
	// - name: user
	//   in: query
	//   description: optional filter by user (available for issue managers)
	//   type: string
	// - name: since
	//   in: query
	//   description: Only show times updated after the given time. This is a timestamp in RFC 3339 format
	//   type: string
	//   format: date-time
	// - name: before
	//   in: query
	//   description: Only show times updated before the given time. This is a timestamp in RFC 3339 format
	//   type: string
	//   format: date-time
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
	//     "$ref": "#/responses/TrackedTimeList"
	//   "400":
	//     "$ref": "#/responses/error"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_repo_list_repo_tracked_times")
	defer span.End()

	span.LogAPIAttrs(attribute.Bool("timetracker_enabled", ctx.Repo.Repository.IsTimetrackerEnabled(ctx)))
	if !ctx.Repo.Repository.IsTimetrackerEnabled(ctx) {
		span.Outcome("refused_timetracker_disabled")
		ctx.APIError(http.StatusBadRequest, "time tracking disabled")
		return
	}

	opts := &issues_model.FindTrackedTimesOptions{
		ListOptions:  utils.GetListOptions(ctx),
		RepositoryID: ctx.Repo.Repository.ID,
	}

	// Filters
	qUser := ctx.FormTrim("user")
	if qUser != "" {
		user, err := user_model.GetUserByName(ctx, qUser)
		if user_model.IsErrUserNotExist(err) {
			ctx.APIError(http.StatusNotFound, err.Error())
			return
		} else if err != nil {
			ctx.APIErrorInternal(err)
			return
		}
		opts.UserID = user.ID
	}

	var err error
	if opts.CreatedBeforeUnix, opts.CreatedAfterUnix, err = context.GetQueryBeforeSince(ctx.Base); err != nil {
		ctx.APIError(http.StatusUnprocessableEntity, err.Error())
		return
	}

	span.LogAPIAttrs(attribute.Int64("tracked_time_user_filter_id", opts.UserID), attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin),
		attribute.Int64("issues_access_mode", int64(ctx.Repo.Permission.UnitAccessMode(unit.TypeIssues))))
	cantSetUser := !ctx.Doer.IsAdmin &&
		opts.UserID != ctx.Doer.ID &&
		!ctx.IsUserRepoWriter([]unit.Type{unit.TypeIssues})

	if cantSetUser {
		if opts.UserID == 0 {
			opts.UserID = ctx.Doer.ID
		} else {
			span.Outcome("refused_other_user_filter")
			ctx.APIError(http.StatusForbidden, "query by user not allowed; not enough rights")
			return
		}
	}

	count, err := issues_model.CountTrackedTimes(ctx, opts)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	trackedTimes, err := issues_model.GetTrackedTimes(ctx, opts)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	if err = trackedTimes.LoadAttributes(ctx); err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	found := len(trackedTimes)
	trackedTimes, err = filterTrackedTimesByAccess(ctx, trackedTimes)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	logListedTrackedTimes(ctx, trackedTimes, opts)
	span.LogAPIAttrs(attribute.Int64("tracked_times_found", int64(found)), attribute.Int64("listed_total", count))

	ctx.SetTotalCountHeader(count)
	ctx.JSON(http.StatusOK, convert.ToTrackedTimeList(ctx, ctx.Doer, trackedTimes))
}

// ListMyTrackedTimes lists all tracked times of the current user
func ListMyTrackedTimes(ctx *context.APIContext) {
	// swagger:operation GET /user/times user userCurrentTrackedTimes
	// ---
	// summary: List the current user's tracked times
	// produces:
	// - application/json
	// parameters:
	// - name: page
	//   in: query
	//   description: page number of results to return (1-based)
	//   type: integer
	// - name: limit
	//   in: query
	//   description: page size of results
	//   type: integer
	// - name: since
	//   in: query
	//   description: Only show times updated after the given time. This is a timestamp in RFC 3339 format
	//   type: string
	//   format: date-time
	// - name: before
	//   in: query
	//   description: Only show times updated before the given time. This is a timestamp in RFC 3339 format
	//   type: string
	//   format: date-time
	// responses:
	//   "200":
	//     "$ref": "#/responses/TrackedTimeList"
	span := utils.StartAPISpan(ctx, "api_user_list_tracked_times")
	defer span.End()

	opts := &issues_model.FindTrackedTimesOptions{
		ListOptions: utils.GetListOptions(ctx),
		UserID:      ctx.Doer.ID,
	}

	var err error
	if opts.CreatedBeforeUnix, opts.CreatedAfterUnix, err = context.GetQueryBeforeSince(ctx.Base); err != nil {
		ctx.APIError(http.StatusUnprocessableEntity, err.Error())
		return
	}

	count, err := issues_model.CountTrackedTimes(ctx, opts)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	trackedTimes, err := issues_model.GetTrackedTimes(ctx, opts)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	if err = trackedTimes.LoadAttributes(ctx); err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	found := len(trackedTimes)
	trackedTimes, err = filterTrackedTimesByAccess(ctx, trackedTimes)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	logListedTrackedTimes(ctx, trackedTimes, opts)
	span.LogAPIAttrs(attribute.Int64("tracked_times_found", int64(found)), attribute.Int64("listed_total", count))

	ctx.SetTotalCountHeader(count)
	ctx.JSON(http.StatusOK, convert.ToTrackedTimeList(ctx, ctx.Doer, trackedTimes))
}
