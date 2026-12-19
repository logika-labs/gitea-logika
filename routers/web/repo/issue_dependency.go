// Copyright 2018 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	issues_model "gitea.dev/models/issues"
	access_model "gitea.dev/models/perm/access"
	"gitea.dev/modules/setting"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
)

// AddDependency adds new dependencies
func AddDependency(ctx *context.Context) {
	span := startIssueUpdate(ctx, "dependency_add")
	defer span.End()
	issueIndex := ctx.PathParamInt64("index")
	issue, err := issues_model.GetIssueByIndex(ctx, ctx.Repo.Repository.ID, issueIndex)
	if err != nil {
		if !issues_model.IsErrIssueNotExist(err) {
			span.Fail(err)
		}
		ctx.ServerError("GetIssueByIndex", err)
		return
	}
	setIssueSpanAttrs(ctx, issue)
	span.Span.SetAttributes(attribute.Bool("repo_dependencies_enabled", ctx.Repo.Repository.IsDependenciesEnabled(ctx)))

	// Check if the Repo is allowed to have dependencies
	if !ctx.Repo.CanCreateIssueDependencies(ctx, ctx.Doer, issue.IsPull) {
		span.Refuse("not_allowed")
		ctx.JSONError(ctx.Locale.TrString("error.permission_denied"))
		return
	}

	depID := ctx.FormInt64("newDependency")

	if err = issue.LoadRepo(ctx); err != nil {
		span.Fail(err)
		ctx.ServerError("LoadRepo", err)
		return
	}

	// Dependency
	dep, err := issues_model.GetIssueByID(ctx, depID)
	if err != nil {
		if !issues_model.IsErrIssueNotExist(err) {
			span.Fail(err)
		}
		span.Refuse("dependency_not_found")
		ctx.JSONError(ctx.Tr("repo.issues.dependency.add_error_dep_issue_not_exist"))
		return
	}
	span.Span.SetAttributes(
		attribute.Int64("dep_issue_id", dep.ID),
		attribute.Int64("dep_repo_id", dep.RepoID),
		attribute.Bool("cross_repo_dependencies_allowed", setting.Service.AllowCrossRepositoryDependencies),
	)

	// Check if both issues are in the same repo if cross repository dependencies is not enabled
	if issue.RepoID != dep.RepoID {
		if !setting.Service.AllowCrossRepositoryDependencies {
			span.Refuse("cross_repo_not_allowed")
			ctx.JSONError(ctx.Tr("repo.issues.dependency.add_error_dep_not_same_repo"))
			return
		}
		if err := dep.LoadRepo(ctx); err != nil {
			span.Fail(err)
			ctx.ServerError("loadRepo", err)
			return
		}
		// Can ctx.Doer read issues in the dep repo?
		depRepoPerm, err := access_model.GetDoerRepoPermission(ctx, dep.Repo, ctx.Doer)
		if err != nil {
			span.Fail(err)
			ctx.ServerError("GetDoerRepoPermission", err)
			return
		}
		span.Span.SetAttributes(attribute.Int64("dep_unit_access_mode", int64(depRepoPerm.UnitAccessMode(issueUnit(dep.IsPull)))))
		if !depRepoPerm.CanReadIssuesOrPulls(dep.IsPull) {
			span.Refuse("dependency_not_readable")
			ctx.JSONError(ctx.Locale.TrString("error.permission_denied"))
			return
		}
	}

	// Check if issue and dependency is the same
	if dep.ID == issue.ID {
		span.Refuse("same_issue")
		ctx.JSONError(ctx.Tr("repo.issues.dependency.add_error_same_issue"))
		return
	}

	err = issues_model.CreateIssueDependency(ctx, ctx.Doer, issue, dep)
	if issues_model.IsErrDependencyExists(err) {
		span.Refuse("dependency_exists")
		ctx.JSONError(ctx.Tr("repo.issues.dependency.add_error_dep_exists"))
		return
	} else if issues_model.IsErrCircularDependency(err) {
		span.Refuse("circular_dependency")
		ctx.JSONError(ctx.Tr("repo.issues.dependency.add_error_cannot_create_circular"))
		return
	} else if err != nil {
		span.Fail(err)
		ctx.ServerError("CreateOrUpdateIssueDependency", err)
		return
	}
	ctx.JSONOK()
}

// RemoveDependency removes the dependency
func RemoveDependency(ctx *context.Context) {
	span := startIssueUpdate(ctx, "dependency_remove")
	defer span.End()
	issueIndex := ctx.PathParamInt64("index")
	issue, err := issues_model.GetIssueByIndex(ctx, ctx.Repo.Repository.ID, issueIndex)
	if err != nil {
		if !issues_model.IsErrIssueNotExist(err) {
			span.Fail(err)
		}
		ctx.ServerError("GetIssueByIndex", err)
		return
	}
	setIssueSpanAttrs(ctx, issue)
	span.Span.SetAttributes(attribute.Bool("repo_dependencies_enabled", ctx.Repo.Repository.IsDependenciesEnabled(ctx)))

	// Check if the Repo is allowed to have dependencies
	if !ctx.Repo.CanCreateIssueDependencies(ctx, ctx.Doer, issue.IsPull) {
		span.Refuse("not_allowed")
		ctx.JSONError(ctx.Locale.TrString("error.permission_denied"))
		return
	}

	depID := ctx.FormInt64("removeDependencyID")

	if err = issue.LoadRepo(ctx); err != nil {
		span.Fail(err)
		ctx.ServerError("LoadRepo", err)
		return
	}

	// Dependency Type
	depTypeStr := ctx.Req.PostFormValue("dependencyType")

	var depType issues_model.DependencyType

	switch depTypeStr {
	case "blockedBy":
		depType = issues_model.DependencyTypeBlockedBy
	case "blocking":
		depType = issues_model.DependencyTypeBlocking
	default:
		span.Refuse("invalid_dependency_type")
		ctx.JSONError("invalid dependency type")
		return
	}

	// Dependency
	dep, err := issues_model.GetIssueByID(ctx, depID)
	if err != nil {
		if !issues_model.IsErrIssueNotExist(err) {
			span.Fail(err)
		}
		ctx.ServerError("GetIssueByID", err)
		return
	}
	span.Span.SetAttributes(
		attribute.Int64("dep_issue_id", dep.ID),
		attribute.Int64("dep_repo_id", dep.RepoID),
		attribute.Bool("cross_repo_dependencies_allowed", setting.Service.AllowCrossRepositoryDependencies),
	)

	// Existing cross-repo dependencies must remain removable even when
	// AllowCrossRepositoryDependencies is disabled, so only enforce that the
	// doer can read the dependency's repository.
	if issue.RepoID != dep.RepoID {
		if err := dep.LoadRepo(ctx); err != nil {
			span.Fail(err)
			ctx.ServerError("loadRepo", err)
			return
		}
		depRepoPerm, err := access_model.GetDoerRepoPermission(ctx, dep.Repo, ctx.Doer)
		if err != nil {
			span.Fail(err)
			ctx.ServerError("GetDoerRepoPermission", err)
			return
		}
		span.Span.SetAttributes(attribute.Int64("dep_unit_access_mode", int64(depRepoPerm.UnitAccessMode(issueUnit(dep.IsPull)))))
		if !depRepoPerm.CanReadIssuesOrPulls(dep.IsPull) {
			span.Refuse("dependency_not_readable")
			ctx.JSONError(ctx.Locale.TrString("error.permission_denied"))
			return
		}
	}

	err = issues_model.RemoveIssueDependency(ctx, ctx.Doer, issue, dep, depType)
	if issues_model.IsErrDependencyNotExists(err) {
		span.Refuse("dependency_not_found")
		ctx.JSONError(ctx.Tr("repo.issues.dependency.add_error_dep_not_exist"))
		return
	} else if err != nil {
		span.Fail(err)
		ctx.ServerError("RemoveIssueDependency", err)
		return
	}
	ctx.JSONOK()
}
