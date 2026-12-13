// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package shared

import (
	"gitea.dev/models/db"
	issues_model "gitea.dev/models/issues"
	access_model "gitea.dev/models/perm/access"
	project_model "gitea.dev/models/project"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unit"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// startScoped opens a span of a handler that serves a site (0, 0), an owner (ownerID) or a repository (repoID) scope.
func startScoped(ctx *context.APIContext, event string, ownerID, repoID int64, attrs ...attribute.KeyValue) trace.Span {
	var doerID int64
	if ctx.Doer != nil {
		doerID = ctx.Doer.ID
	}
	attrs = append(attrs,
		attribute.Int64("user_id", doerID),
		attribute.Bool("doer_is_site_admin", ctx.IsUserSiteAdmin()),
		attribute.Int64("scope_owner_id", ownerID),
		attribute.Int64("scope_repo_id", repoID))
	return utils.StartAction(ctx, event, attrs...)
}

// countUnreadable counts the items whose repository the doer cannot read the actions of: what an owner-level listing must
// never show.
func countUnreadable(ctx *context.APIContext, repos []*repo_model.Repository) int {
	readable := map[int64]bool{}
	unreadable := 0
	for _, repo := range repos {
		if repo == nil {
			continue
		}
		ok, seen := readable[repo.ID]
		if !seen {
			permission, err := access_model.GetDoerRepoPermission(ctx, repo, ctx.Doer)
			ok = err == nil && permission.CanRead(unit.TypeActions)
			readable[repo.ID] = ok
		}
		if !ok {
			unreadable++
		}
	}
	return unreadable
}

func projectTypeName(t project_model.Type) string {
	switch t {
	case project_model.TypeRepository:
		return "repository"
	case project_model.TypeOrganization:
		return "organization"
	}
	return "individual"
}

// startProject opens a span of a project handler, with the scope (repository, organization or user) the project is looked up in.
func startProject(ctx *context.APIContext, event string, scope projectScope, attrs ...attribute.KeyValue) trace.Span {
	return startScoped(ctx, event, scope.ownerID(), scope.repoID(),
		append(attrs, attribute.String("project_scope_type", projectTypeName(scope.Type)))...)
}

func countProjectRows(ctx *context.APIContext, bean any, column string, id int64) int64 {
	n, err := db.GetEngine(ctx).Where(column+" = ?", id).Count(bean)
	if err != nil {
		return -1
	}
	return n
}

func recordProjectIssue(ctx *context.APIContext, span trace.Span, column *project_model.Column, issue *issues_model.Issue) {
	attrs := []attribute.KeyValue{
		attribute.Int64("project_id", column.ProjectID), attribute.Int64("project_column_id", column.ID),
		attribute.Int64("issue_id", issue.ID), attribute.Int64("issue_repo_id", issue.RepoID),
	}
	if err := issue.LoadRepo(ctx); err == nil && issue.Repo != nil {
		attrs = append(attrs, attribute.Int64("issue_repo_owner_id", issue.Repo.OwnerID), attribute.Bool("issue_repo_is_archived", issue.Repo.IsArchived))
		if perm, err := access_model.GetDoerRepoPermission(ctx, issue.Repo, ctx.Doer); err == nil {
			attrs = append(attrs, attribute.Bool("doer_can_read_issue_repo", perm.CanReadIssuesOrPulls(issue.IsPull)))
		}
	}
	span.SetAttributes(attrs...)
}

func recordIssueInColumnAfter(ctx *context.APIContext, span trace.Span, column *project_model.Column, issue *issues_model.Issue) {
	var row project_model.ProjectIssue
	found, err := db.GetEngine(ctx).Where("issue_id = ? AND project_id = ?", issue.ID, column.ProjectID).Get(&row)
	if err != nil {
		return
	}
	span.SetAttributes(attribute.Bool("issue_in_project_after", found),
		attribute.Bool("issue_in_column_after", found && row.ProjectColumnID == column.ID))
}
