// Copyright 2024 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package markup

import (
	"context"
	"errors"
	"fmt"
	"html/template"

	"gitea.dev/models/issues"
	"gitea.dev/models/perm/access"
	"gitea.dev/models/repo"
	"gitea.dev/models/unit"
	"gitea.dev/modules/htmlutil"
	"gitea.dev/modules/markup"
	"gitea.dev/modules/util"
	gitea_context "gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

func renderRepoIssueIconTitle(ctx context.Context, opts markup.RenderIssueIconTitleOptions) (_ template.HTML, err error) {
	ctx, span := tracer.Start(ctx, "markup_issue_title", trace.WithAttributes(
		attribute.Bool("markup_cross_repo", opts.OwnerName != ""),
		attribute.Int64("issue_index", opts.IssueIndex),
	))
	outcome := ""
	defer func() { endRenderSpan(span, &outcome, err) }()
	webCtx := gitea_context.GetWebContext(ctx)
	if webCtx == nil {
		outcome = "skipped_no_web_context"
		return "", errors.New("context is not a web context")
	}

	textIssueIndex := fmt.Sprintf("(#%d)", opts.IssueIndex)
	dbRepo := webCtx.Repo.Repository
	if opts.OwnerName != "" {
		dbRepo, err = repo.GetRepositoryByOwnerAndName(ctx, opts.OwnerName, opts.RepoName)
		if err != nil {
			return "", err
		}
		textIssueIndex = fmt.Sprintf("(%s/%s#%d)", dbRepo.OwnerName, dbRepo.Name, opts.IssueIndex)
	}
	if dbRepo == nil {
		outcome = "skipped_no_repo"
		return "", nil
	}
	span.SetAttributes(attribute.Int64("repo_id", dbRepo.ID), attribute.Int64("actor_id", actorID(webCtx.Doer)))

	issue, err := issues.GetIssueByIndex(ctx, dbRepo.ID, opts.IssueIndex)
	if err != nil {
		return "", err
	}

	permission := webCtx.Repo.Permission
	if webCtx.Repo.Repository == nil || dbRepo.ID != webCtx.Repo.Repository.ID {
		permission, err = access.GetDoerRepoPermission(ctx, dbRepo, webCtx.Doer)
		if err != nil {
			return "", err
		}
	}
	issueUnit := util.Iif(issue.IsPull, unit.TypePullRequests, unit.TypeIssues)
	span.SetAttributes(
		attribute.Int64("issue_id", issue.ID),
		attribute.Bool("issue_is_pull", issue.IsPull),
		attribute.Int64("unit_access_mode", int64(permission.UnitAccessMode(issueUnit))),
	)
	if !permission.CanReadIssuesOrPulls(issue.IsPull) {
		return "", util.ErrPermissionDenied
	}

	if issue.IsPull {
		if err = issue.LoadPullRequest(ctx); err != nil {
			return "", err
		}
	}

	htmlIcon, err := webCtx.RenderToHTML("shared/issueicon", issue)
	if err != nil {
		return "", err
	}

	return htmlutil.HTMLFormat(`<a href="%s">%s %s %s</a>`, opts.LinkHref, htmlIcon, issue.Title, textIssueIndex), nil
}
