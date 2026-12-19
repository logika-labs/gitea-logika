// Copyright 2024 The Gitea Authors.
// SPDX-License-Identifier: MIT

package shared

import (
	"errors"
	"net/http"

	user_model "gitea.dev/models/user"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/util"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/context"
	"gitea.dev/services/convert"
	user_service "gitea.dev/services/user"

	"go.opentelemetry.io/otel/attribute"
)

func ListBlocks(ctx *context.APIContext, blocker *user_model.User) {
	span := utils.StartAPISpan(ctx, "api_shared_list", append(scopeAttrs(ctx, blocker.ID, 0), attribute.String("api_operation", "shared.ListBlocks"))...)
	defer span.End()

	listOptions := utils.GetListOptions(ctx)
	blocks, total, err := user_model.FindBlockings(ctx, &user_model.FindBlockingOptions{
		ListOptions: listOptions,
		BlockerID:   blocker.ID,
	})
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	if err := user_model.BlockingList(blocks).LoadAttributes(ctx); err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	otherBlocker := 0
	users := make([]*api.User, 0, len(blocks))
	for _, b := range blocks {
		if b.BlockerID != blocker.ID {
			otherBlocker++
		}
		users = append(users, convert.ToUser(ctx, b.Blockee, blocker))
	}
	span.LogAPIAttrs(listAttrs(ctx, listOptions.PageSize, len(users), total, otherBlocker, 0, 0)...)

	ctx.SetLinkHeader(total, listOptions.PageSize)
	ctx.SetTotalCountHeader(total)
	ctx.JSON(http.StatusOK, &users)
}

func CheckUserBlock(ctx *context.APIContext, blocker *user_model.User) {
	span := utils.StartAPISpan(ctx, "api_shared_block_check", attribute.Int64("blocker_id", blocker.ID))
	defer span.End()

	blockee, err := user_model.GetUserByName(ctx, ctx.PathParam("username"))
	if err != nil {
		ctx.APIErrorAuto(err)
		return
	}
	span.LogAPIAttrs(attribute.Int64("blockee_id", blockee.ID), attribute.Bool("block_exists_before", user_model.HasBlocking(ctx, blockee.ID, blocker.ID)))

	_, err = user_model.GetBlocking(ctx, blocker.ID, blockee.ID)
	if errors.Is(err, util.ErrNotExist) {
		ctx.Status(http.StatusNotFound)
	} else if err == nil {
		ctx.Status(http.StatusNoContent)
	} else {
		ctx.APIErrorInternal(err)
	}
}

func BlockUser(ctx *context.APIContext, blocker *user_model.User) {
	span := utils.StartAPISpan(ctx, "api_shared_block_user", attribute.Int64("blocker_id", blocker.ID), attribute.Bool("blocker_is_org", blocker.IsOrganization()))
	defer span.End()

	blockee, err := user_model.GetUserByName(ctx, ctx.PathParam("username"))
	if err != nil {
		ctx.APIErrorAuto(err)
		return
	}
	logBlockState(ctx, span, blocker, blockee)
	defer func() {
		span.LogAPIAttrs(attribute.Bool("block_exists_after", user_model.HasBlocking(ctx, blockee.ID, blocker.ID)))
	}()

	if err := user_service.BlockUser(ctx, ctx.Doer, blocker, blockee, ctx.FormString("note")); err != nil {
		if errors.Is(err, user_model.ErrCanNotBlock) || errors.Is(err, user_model.ErrBlockOrganization) {
			ctx.APIError(http.StatusBadRequest, err.Error())
		} else {
			ctx.APIErrorInternal(err)
		}
		return
	}

	ctx.Status(http.StatusNoContent)
}

func UnblockUser(ctx *context.APIContext, doer, blocker *user_model.User) {
	span := utils.StartAPISpan(ctx, "api_shared_unblock_user", attribute.Int64("blocker_id", blocker.ID), attribute.Bool("blocker_is_org", blocker.IsOrganization()))
	defer span.End()

	blockee, err := user_model.GetUserByName(ctx, ctx.PathParam("username"))
	if err != nil {
		ctx.APIErrorAuto(err)
		return
	}
	logBlockState(ctx, span, blocker, blockee)
	defer func() {
		span.LogAPIAttrs(attribute.Bool("block_exists_after", user_model.HasBlocking(ctx, blockee.ID, blocker.ID)))
	}()

	if err := user_service.UnblockUser(ctx, doer, blocker, blockee); err != nil {
		if errors.Is(err, user_model.ErrCanNotUnblock) || errors.Is(err, user_model.ErrBlockOrganization) {
			ctx.APIError(http.StatusBadRequest, err.Error())
		} else {
			ctx.APIErrorInternal(err)
		}
		return
	}

	ctx.Status(http.StatusNoContent)
}

// logBlockState logs the blockee and whether the block was stored before the change.
func logBlockState(ctx *context.APIContext, span *utils.APISpan, blocker, blockee *user_model.User) {
	span.LogAPIAttrs(
		attribute.Int64("blockee_id", blockee.ID),
		attribute.Bool("blockee_is_org", blockee.IsOrganization()),
		attribute.Bool("block_exists_before", user_model.HasBlocking(ctx, blockee.ID, blocker.ID)),
	)
}
