// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package shared

import (
	"gitea.dev/models/db"
	project_model "gitea.dev/models/project"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
	"xorm.io/builder"
)

// scopeAttrs is the owner or repository a shared helper was asked to act within, beside who asks.
func scopeAttrs(ctx *context.APIContext, ownerID, repoID int64) []attribute.KeyValue {
	return []attribute.KeyValue{
		attribute.Int64("route_scope_owner_id", ownerID),
		attribute.Int64("route_scope_repo_id", repoID),
		attribute.Bool("actor_is_admin", ctx.Doer != nil && ctx.Doer.IsAdmin),
	}
}

// listAttrs is what a list answered; the counts come from the rows returned, not from the query that chose them.
func listAttrs(ctx *context.APIContext, pageSize, returned int, total int64, otherScope, private, mismatched int) []attribute.KeyValue {
	return []attribute.KeyValue{
		attribute.Bool("is_signed_in", ctx.IsSigned),
		attribute.Bool("token_public_only", ctx.PublicOnly),
		attribute.Int("list_page_size", pageSize),
		attribute.Int("list_returned", returned),
		attribute.Int64("list_total", total),
		attribute.Int("list_other_owner_returned", otherScope),
		attribute.Int("list_private_returned", private),
		attribute.Int("list_filter_mismatched_returned", mismatched),
	}
}

// logStoredProject reads a project back by its id alone after a write.
func logStoredProject(ctx *context.APIContext, span *utils.APISpan, id int64) {
	stored, has, err := db.GetByID[project_model.Project](ctx, id)
	if err != nil {
		span.Fail(err)
		return
	}
	span.LogAPIAttrs(attribute.Int64("project_id", id), attribute.Bool("project_exists_after", has))
	if has {
		span.LogAPIAttrs(attribute.Int64("project_repo_id_after", stored.RepoID), attribute.Int64("project_owner_id_after", stored.OwnerID),
			attribute.Int64("project_type_after", int64(stored.Type)), attribute.Bool("project_closed_after", stored.IsClosed))
	}
}

// logStoredColumn reads a column back by its id alone after a write.
func logStoredColumn(ctx *context.APIContext, span *utils.APISpan, id int64) {
	stored, has, err := db.GetByID[project_model.Column](ctx, id)
	if err != nil {
		span.Fail(err)
		return
	}
	span.LogAPIAttrs(attribute.Int64("column_id", id), attribute.Bool("column_exists_after", has))
	if has {
		span.LogAPIAttrs(attribute.Int64("column_project_id_after", stored.ProjectID), attribute.Int64("column_sorting_after", int64(stored.Sorting)),
			attribute.Bool("column_default_after", stored.Default))
	}
}

// logIssueColumn reads which column of the project the issue sits in after a write, 0 when it is not on the project.
func logIssueColumn(ctx *context.APIContext, span *utils.APISpan, issueID, projectID int64) {
	pi, has, err := db.Get[project_model.ProjectIssue](ctx, builder.Eq{"issue_id": issueID, "project_id": projectID})
	if err != nil {
		span.Fail(err)
		return
	}
	var columnID int64
	if has {
		columnID = pi.ProjectColumnID
	}
	span.LogAPIAttrs(attribute.Int64("issue_column_id_after", columnID))
}
