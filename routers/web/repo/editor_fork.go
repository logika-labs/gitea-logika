// Copyright 2025 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"net/http"

	"gitea.dev/models/unit"
	"gitea.dev/modules/templates"
	"gitea.dev/routers/web/repo/repotrace"
	"gitea.dev/services/context"
	repo_service "gitea.dev/services/repository"
)

const tplEditorFork templates.TplName = "repo/editor/fork"

func ForkToEdit(ctx *context.Context) {
	span := repotrace.StartPageView(ctx, "editor_fork", unit.TypeCode)
	defer span.End()

	ctx.HTML(http.StatusOK, tplEditorFork)
}

func ForkToEditPost(ctx *context.Context) {
	span := repotrace.StartUserAction(ctx, "fork_to_edit")
	defer span.End()

	ForkRepoTo(ctx, ctx.Doer, repo_service.ForkRepoOptions{
		BaseRepo:     ctx.Repo.Repository,
		Name:         getUniqueRepositoryName(ctx, ctx.Doer.ID, ctx.Repo.Repository.Name),
		Description:  ctx.Repo.Repository.Description,
		SingleBranch: ctx.Repo.Repository.DefaultBranch, // maybe we only need the default branch in the fork?
	})
	if ctx.Written() {
		return
	}
	ctx.JSONRedirect("") // reload the page, the new fork should be editable now
}
