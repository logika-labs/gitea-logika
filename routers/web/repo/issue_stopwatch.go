// Copyright 2017 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	issues_model "gitea.dev/models/issues"
	"gitea.dev/services/context"
	notify_service "gitea.dev/services/notify"
)

// IssueStartStopwatch creates a stopwatch for the given issue.
func IssueStartStopwatch(c *context.Context) {
	span := startIssueUpdate(c, "stopwatch_start")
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

	if ok, err := issues_model.CreateIssueStopwatch(c, c.Doer, issue); err != nil {
		span.Fail(err)
		c.ServerError("CreateIssueStopwatch", err)
		return
	} else if !ok {
		span.Refuse("stopwatch_exists")
		c.Flash.Warning(c.Tr("repo.issues.stopwatch_already_created"))
	} else {
		c.Flash.Success(c.Tr("repo.issues.tracker_auto_close"))
		notify_service.StopwatchChanged(c, c.Doer)
	}
	c.JSONRedirect("")
}

// IssueStopStopwatch stops a stopwatch for the given issue.
func IssueStopStopwatch(c *context.Context) {
	span := startIssueUpdate(c, "stopwatch_stop")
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

	if ok, err := issues_model.FinishIssueStopwatch(c, c.Doer, issue); err != nil {
		span.Fail(err)
		c.ServerError("FinishIssueStopwatch", err)
		return
	} else if !ok {
		span.Refuse("stopwatch_not_running")
		c.Flash.Warning(c.Tr("repo.issues.stopwatch_already_stopped"))
	} else {
		notify_service.StopwatchChanged(c, c.Doer)
	}
	c.JSONRedirect("")
}

// CancelStopwatch cancel the stopwatch
func CancelStopwatch(c *context.Context) {
	span := startIssueUpdate(c, "stopwatch_cancel")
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

	if _, err := issues_model.CancelStopwatch(c, c.Doer, issue); err != nil {
		span.Fail(err)
		c.ServerError("CancelStopwatch", err)
		return
	}

	notify_service.StopwatchChanged(c, c.Doer)
	c.JSONRedirect("")
}
