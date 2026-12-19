// Copyright 2017 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"net/http"
	"strings"
	"time"

	"gitea.dev/models/db"
	issues_model "gitea.dev/models/issues"
	"gitea.dev/modules/util"
	"gitea.dev/modules/web"
	"gitea.dev/services/context"
	"gitea.dev/services/forms"
	issue_service "gitea.dev/services/issue"

	"go.opentelemetry.io/otel/attribute"
)

// AddTimeManually tracks time manually
func AddTimeManually(c *context.Context) {
	span := startIssueUpdate(c, "time_add")
	defer span.End()
	form := web.GetForm[*forms.AddTimeManuallyForm](c)
	issue := GetActionIssue(c)
	if c.Written() {
		return
	}
	setTimetrackerSpanAttrs(c, issue)
	if !c.Repo.CanUseTimetracker(c, issue, c.Doer) {
		span.Refuse("timetracker_not_allowed")
		c.NotFound(nil)
		return
	}

	if c.HasError() {
		span.Refuse("invalid_form")
		c.JSONError(c.GetErrMsg())
		return
	}

	total := time.Duration(form.Hours)*time.Hour + time.Duration(form.Minutes)*time.Minute
	span.Span.SetAttributes(attribute.Int64("tracked_seconds", int64(total.Seconds())))

	if total <= 0 {
		span.Refuse("time_not_positive")
		c.JSONError(c.Tr("repo.issues.add_time_sum_to_small"))
		return
	}

	if _, err := issues_model.AddTime(c, c.Doer, issue, int64(total.Seconds()), time.Now()); err != nil {
		span.Fail(err)
		c.ServerError("AddTime", err)
		return
	}

	c.JSONRedirect("")
}

// DeleteTime deletes tracked time
func DeleteTime(c *context.Context) {
	span := startIssueUpdate(c, "time_delete")
	defer span.End()
	issue := GetActionIssue(c)
	if c.Written() {
		return
	}
	setTimetrackerSpanAttrs(c, issue)
	if !c.Repo.CanUseTimetracker(c, issue, c.Doer) {
		span.Refuse("timetracker_not_allowed")
		c.NotFound(nil)
		return
	}

	t, err := issues_model.GetTrackedTimeByID(c, issue.ID, c.PathParamInt64("timeid"))
	if err != nil {
		if db.IsErrNotExist(err) {
			c.NotFound(err)
			return
		}
		span.Fail(err)
		c.HTTPError(http.StatusInternalServerError, "GetTrackedTimeByID", err.Error())
		return
	}
	span.Span.SetAttributes(attribute.Int64("tracked_time_user_id", t.UserID), attribute.Int64("tracked_seconds", t.Time))

	// only OP or admin may delete
	if !c.IsSigned || (!c.IsUserSiteAdmin() && c.Doer.ID != t.UserID) {
		span.Refuse("not_time_owner")
		c.HTTPError(http.StatusForbidden, "not allowed")
		return
	}

	if err = issues_model.DeleteTime(c, t); err != nil {
		span.Fail(err)
		c.ServerError("DeleteTime", err)
		return
	}

	c.Flash.Success(c.Tr("repo.issues.del_time_history", util.SecToHours(t.Time)))
	c.JSONRedirect("")
}

func UpdateIssueTimeEstimate(ctx *context.Context) {
	span := startIssueUpdate(ctx, "time_estimate")
	defer span.End()
	issue := GetActionIssue(ctx)
	if ctx.Written() {
		return
	}

	if !ctx.IsSigned || (!issue.IsPoster(ctx.Doer.ID) && !ctx.Repo.Permission.CanWriteIssuesOrPulls(issue.IsPull)) {
		span.Refuse("not_poster_or_writer")
		ctx.HTTPError(http.StatusForbidden)
		return
	}

	timeStr := strings.TrimSpace(ctx.FormString("time_estimate"))

	total, err := util.TimeEstimateParse(timeStr)
	if err != nil {
		span.Refuse("invalid_time_estimate")
		ctx.JSONError(ctx.Tr("repo.issues.time_estimate_invalid"))
		return
	}

	// No time changed
	if issue.TimeEstimate == total {
		ctx.JSONRedirect("")
		return
	}

	if err := issue_service.ChangeTimeEstimate(ctx, issue, ctx.Doer, total); err != nil {
		span.Fail(err)
		ctx.ServerError("ChangeTimeEstimate", err)
		return
	}

	ctx.JSONRedirect("")
}
