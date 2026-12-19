// Copyright 2025 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	repo_model "gitea.dev/models/repo"
	"gitea.dev/routers/web/repo/repotrace"
	"gitea.dev/services/context"
	repo_service "gitea.dev/services/repository"

	"go.opentelemetry.io/otel/attribute"
)

func acceptTransfer(ctx *context.Context) {
	err := repo_service.AcceptTransferOwnership(ctx, ctx.Repo.Repository, ctx.Doer)
	if err == nil {
		logRepoAfter(ctx, ctx.Repo.Repository.ID)
		ctx.Flash.Success(ctx.Tr("repo.settings.transfer.success"))
		ctx.JSONRedirect(ctx.Repo.Repository.Link())
		return
	}
	handleRepoActionError(ctx, err)
}

func rejectTransfer(ctx *context.Context) {
	err := repo_service.RejectRepositoryTransfer(ctx, ctx.Repo.Repository, ctx.Doer)
	if err == nil {
		logRepoAfter(ctx, ctx.Repo.Repository.ID)
		ctx.Flash.Success(ctx.Tr("repo.settings.transfer.rejected"))
		ctx.JSONRedirect(ctx.Repo.Repository.Link())
		return
	}
	handleRepoActionError(ctx, err)
}

func ActionTransfer(ctx *context.Context) {
	span := repotrace.StartUserAction(ctx, "transfer", attribute.String("action_requested", ctx.PathParam("action")))
	defer span.End()
	span.Span.SetAttributes(attribute.Int64("repo_status_before", int64(ctx.Repo.Repository.Status)))
	if transfer, err := repo_model.GetPendingRepositoryTransfer(ctx, ctx.Repo.Repository); err == nil {
		span.Span.SetAttributes(attribute.Int64("transfer_recipient_id", transfer.RecipientID))
	}
	switch ctx.PathParam("action") {
	case "accept_transfer":
		acceptTransfer(ctx)
	case "reject_transfer":
		rejectTransfer(ctx)
	}
}
