// Copyright 2025 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"net/http"

	repo_model "gitea.dev/models/repo"
	"gitea.dev/modules/templates"
	"gitea.dev/routers/web/repo/repotrace"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
)

const tplWatch templates.TplName = "repo/header/watch"

func ActionWatch(ctx *context.Context) {
	span := repotrace.StartUserAction(ctx, "watch", attribute.String("action_requested", ctx.PathParam("action")))
	defer span.End()

	action := ctx.PathParam("action")
	var err error
	switch action {
	case "ignore":
		err = repo_model.WatchRepoWithOptions(ctx, ctx.Doer, ctx.Repo.Repository, repo_model.WatchOptions{Mode: repo_model.WatchModeDont})
	case "participate":
		err = repo_model.WatchRepoWithOptions(ctx, ctx.Doer, ctx.Repo.Repository, repo_model.WatchOptions{Mode: repo_model.WatchModeNone})
	case "watch":
		err = repo_model.WatchRepoWithOptions(ctx, ctx.Doer, ctx.Repo.Repository, repo_model.WatchOptions{Mode: repo_model.WatchModeNormal, WatchPullRequests: true, WatchIssues: true, WatchReleases: true})
	default:
		return // impossible
	}
	if err != nil {
		handleRepoActionError(ctx, err)
		return
	}

	watch, err := repo_model.GetWatch(ctx, ctx.Doer.ID, ctx.Repo.Repository.ID)
	if err != nil {
		ctx.ServerError("GetWatch", err)
		return
	}
	span.Span.SetAttributes(attribute.Int64("watch_mode_after", int64(watch.Mode)))
	ctx.Data["RepoWatch"] = watch

	ctx.Data["Repository"], err = repo_model.GetRepositoryByName(ctx, ctx.Repo.Repository.OwnerID, ctx.Repo.Repository.Name)
	if err != nil {
		ctx.ServerError("GetRepositoryByName", err)
		return
	}
	ctx.HTML(http.StatusOK, tplWatch)
}

// ActionWatchOptions watches the repository with a custom selection of events
func ActionWatchOptions(ctx *context.Context) {
	span := repotrace.StartUserAction(ctx, "watch_options")
	defer span.End()

	opts := repo_model.WatchOptions{ // clearing every event is allowed, it leaves the participating state
		Mode:              repo_model.WatchModeCustom,
		WatchPullRequests: ctx.FormBool("pull_requests"),
		WatchIssues:       ctx.FormBool("issues"),
		WatchReleases:     ctx.FormBool("releases"),
	}
	span.Span.SetAttributes(
		attribute.Bool("watch_issues_requested", opts.WatchIssues),
		attribute.Bool("watch_pulls_requested", opts.WatchPullRequests),
		attribute.Bool("watch_releases_requested", opts.WatchReleases),
	)
	if err := repo_model.WatchRepoWithOptions(ctx, ctx.Doer, ctx.Repo.Repository, opts); err != nil {
		handleRepoActionError(ctx, err)
		return
	}
	if watch, err := repo_model.GetWatch(ctx, ctx.Doer.ID, ctx.Repo.Repository.ID); err == nil {
		span.Span.SetAttributes(
			attribute.Int64("watch_mode_after", int64(watch.Mode)),
			attribute.Bool("watch_issues_after", watch.IncludeIssues),
			attribute.Bool("watch_pulls_after", watch.IncludePullRequests),
			attribute.Bool("watch_releases_after", watch.IncludeReleases),
		)
	}
	ctx.JSONRedirect("")
}
