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

const tplStarUnstar templates.TplName = "repo/header/star"

func ActionStar(ctx *context.Context) {
	span := repotrace.StartUserAction(ctx, "star", attribute.String("action_requested", ctx.PathParam("action")))
	defer span.End()

	err := repo_model.StarRepo(ctx, ctx.Doer, ctx.Repo.Repository, ctx.PathParam("action") == "star")
	if err != nil {
		handleRepoActionError(ctx, err)
		return
	}

	ctx.Data["IsStaringRepo"] = repo_model.IsStaring(ctx, ctx.Doer.ID, ctx.Repo.Repository.ID)
	span.Span.SetAttributes(attribute.Bool("starred_after", ctx.Data["IsStaringRepo"].(bool)))
	ctx.Data["Repository"], err = repo_model.GetRepositoryByName(ctx, ctx.Repo.Repository.OwnerID, ctx.Repo.Repository.Name)
	if err != nil {
		ctx.ServerError("GetRepositoryByName", err)
		return
	}
	ctx.HTML(http.StatusOK, tplStarUnstar)
}
