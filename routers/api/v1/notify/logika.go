// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package notify

import (
	activities_model "gitea.dev/models/activities"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// filterAttributes logs the status and subject filters as the caller asked beside what the query applies, so a filter
// whose values all resolve to nothing, and so narrows to nothing, can be told from one that narrows.
func filterAttributes(ctx *context.APIContext, opts *activities_model.FindNotificationOptions) []attribute.KeyValue {
	return []attribute.KeyValue{
		attribute.Bool("filter_all_requested", ctx.FormBool("all")),
		attribute.Int("status_types_requested", len(ctx.FormStrings("status-types"))),
		attribute.Int("status_types_applied", len(opts.Status)),
		attribute.Int("subject_types_requested", len(ctx.FormStrings("subject-type"))),
		attribute.Int("subject_sources_applied", len(opts.Source)),
	}
}

func recordListed(span trace.Span, ctx *context.APIContext, nl []*activities_model.Notification, total int64, repoID int64) {
	otherUsers, otherRepos := 0, 0
	for _, n := range nl {
		if n.UserID != ctx.Doer.ID {
			otherUsers++
		}
		if repoID != 0 && n.RepoID != repoID {
			otherRepos++
		}
	}
	span.SetAttributes(attribute.Int("notifications_listed", len(nl)), attribute.Int64("notifications_total", total),
		attribute.Int("notifications_listed_of_other_users", otherUsers),
		attribute.Int("notifications_listed_of_other_repos", otherRepos))
}

func recordMatched(span trace.Span, ctx *context.APIContext, nl []*activities_model.Notification, updated int, repoID int64) {
	otherUsers, otherRepos := 0, 0
	for _, n := range nl {
		if n.UserID != ctx.Doer.ID {
			otherUsers++
		}
		if repoID != 0 && n.RepoID != repoID {
			otherRepos++
		}
	}
	span.SetAttributes(attribute.Int("notifications_matched", len(nl)), attribute.Int("notifications_changed", updated),
		attribute.Int("notifications_matched_of_other_users", otherUsers),
		attribute.Int("notifications_matched_of_other_repos", otherRepos))
}

func toStatusAttributes(ctx *context.APIContext) []attribute.KeyValue {
	requested := ctx.FormString("to-status")
	return []attribute.KeyValue{
		attribute.String("to_status_requested", requested),
		attribute.Bool("to_status_valid", requested == "" || statusStringToNotificationStatus(requested) != 0),
	}
}
