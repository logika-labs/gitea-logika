// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package notify

import (
	"slices"
	"strings"

	activities_model "gitea.dev/models/activities"
	"gitea.dev/models/db"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
)

func statusName(s activities_model.NotificationStatus) string {
	switch s {
	case activities_model.NotificationStatusUnread:
		return "unread"
	case activities_model.NotificationStatusRead:
		return "read"
	case activities_model.NotificationStatusPinned:
		return "pinned"
	}
	return "unknown"
}

func statusNames(statuses []activities_model.NotificationStatus) []string {
	names := make([]string, len(statuses))
	for i, s := range statuses {
		names[i] = statusName(s)
	}
	return names
}

func sourceNames(sources []activities_model.NotificationSource) []string {
	names := make([]string, len(sources))
	for i, s := range sources {
		switch s {
		case activities_model.NotificationSourceIssue:
			names[i] = "issue"
		case activities_model.NotificationSourcePullRequest:
			names[i] = "pull"
		case activities_model.NotificationSourceCommit:
			names[i] = "commit"
		case activities_model.NotificationSourceRepository:
			names[i] = "repository"
		default:
			names[i] = "unknown"
		}
	}
	return names
}

// outsideScope counts the notifications that are not the actor's, or not the route's repository's when it names one.
func outsideScope(ctx *context.APIContext, nl []*activities_model.Notification, repoID int64) int {
	n := 0
	for _, notif := range nl {
		if notif.UserID != ctx.Doer.ID || (repoID != 0 && notif.RepoID != repoID) {
			n++
		}
	}
	return n
}

// logNotificationsListed logs a notification list's filters beside how many listed rows fall outside them.
func logNotificationsListed(ctx *context.APIContext, operation string, opts *activities_model.FindNotificationOptions, nl []*activities_model.Notification, total int64) {
	outside := 0
	for _, n := range nl {
		if (len(opts.Status) > 0 && !slices.Contains(opts.Status, n.Status)) ||
			(len(opts.Source) > 0 && !slices.Contains(opts.Source, n.Source)) ||
			(opts.UpdatedBeforeUnix != 0 && int64(n.UpdatedUnix) > opts.UpdatedBeforeUnix) ||
			(opts.UpdatedAfterUnix != 0 && int64(n.UpdatedUnix) < opts.UpdatedAfterUnix) {
			outside++
		}
	}
	utils.LogListed(ctx, operation, opts.ListOptions, len(nl), total,
		attribute.StringSlice("notification_statuses_filter", statusNames(opts.Status)),
		attribute.StringSlice("notification_sources_filter", sourceNames(opts.Source)),
		attribute.Int64("listed_foreign", int64(outsideScope(ctx, nl, opts.RepoID))),
		attribute.Int64("listed_outside_filter", int64(outside)))
}

// logBulkStatusChange logs what a bulk status change matched and changed, and counts apart the actor's
// notifications it was asked to move that are still not in the target status.
func logBulkStatusChange(ctx *context.APIContext, span *utils.APISpan, opts *activities_model.FindNotificationOptions,
	nl, updated []*activities_model.Notification, target activities_model.NotificationStatus,
) {
	span.LogAPIAttrs(
		attribute.StringSlice("notification_statuses_filter", statusNames(opts.Status)),
		attribute.Int64("notification_last_read_unix", opts.UpdatedBeforeUnix),
		attribute.String("notification_to_status_given", toStatusGiven(ctx)),
		attribute.Int64("notification_status_code_target", int64(target)),
		attribute.Int64("notifications_matched", int64(len(nl))),
		attribute.Int64("notifications_foreign", int64(outsideScope(ctx, nl, opts.RepoID))),
		attribute.Int64("notifications_updated", int64(len(updated))))
	sess := db.GetEngine(ctx).Where("user_id = ?", ctx.Doer.ID).And("status <> ?", target)
	if opts.RepoID != 0 {
		sess.And("repo_id = ?", opts.RepoID)
	}
	if len(opts.Status) > 0 {
		sess.In("status", opts.Status)
	}
	if opts.UpdatedBeforeUnix != 0 {
		sess.And("updated_unix <= ?", opts.UpdatedBeforeUnix)
	}
	left, err := sess.Count(new(activities_model.Notification))
	if err != nil {
		span.Fail(err)
		return
	}
	span.LogAPIAttrs(attribute.Int64("notifications_left_in_status", left))
}

func toStatusGiven(ctx *context.APIContext) string {
	return strings.ToLower(strings.TrimSpace(ctx.FormString("to-status")))
}
