// Copyright 2024 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package user

import (
	"errors"

	org_model "gitea.dev/models/organization"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/util"
	"gitea.dev/modules/web"
	"gitea.dev/routers/web/webop"
	"gitea.dev/services/context"
	"gitea.dev/services/forms"
	user_service "gitea.dev/services/user"

	"go.opentelemetry.io/otel/attribute"
)

func BlockedUsers(ctx *context.Context, blocker *user_model.User) {
	blocks, _, err := user_model.FindBlockings(ctx, &user_model.FindBlockingOptions{
		BlockerID: blocker.ID,
	})
	if err != nil {
		ctx.ServerError("FindBlockings", err)
		return
	}
	if err := user_model.BlockingList(blocks).LoadAttributes(ctx); err != nil {
		ctx.ServerError("LoadAttributes", err)
		return
	}
	ctx.Data["UserBlocks"] = blocks
}

func blockedUsersPost(ctx *context.Context, op *webop.Op, form *forms.BlockUserForm, blocker *user_model.User) error {
	blockee, err := user_model.GetUserByName(ctx, form.Blockee)
	if err != nil {
		return err
	}
	op.SetWebAttrs(attribute.Int64("blockee_id", blockee.ID))

	switch form.Action {
	case "block":
		err = user_service.BlockUser(ctx, ctx.Doer, blocker, blockee, form.Note)
		if errors.Is(err, util.ErrInvalidArgument) {
			return util.ErrorWrapTranslatable(err, "user.block.block.failure", err.Error())
		}
		return err
	case "unblock":
		err = user_service.UnblockUser(ctx, ctx.Doer, blocker, blockee)
		if errors.Is(err, util.ErrInvalidArgument) {
			return util.ErrorWrapTranslatable(err, "user.block.unblock.failure", err.Error())
		}
		return err
	case "note":
		block, err := user_model.GetBlocking(ctx, blocker.ID, blockee.ID)
		if err != nil {
			return err
		}
		return user_model.UpdateBlockingNote(ctx, block.ID, form.Note)
	}
	setting.PanicInDevOrTesting("Unknown action: %q", form.Action)
	return errors.New("unknown action")
}

func BlockedUsersPost(ctx *context.Context, blocker *user_model.User, redirect string) {
	form := web.GetForm[*forms.BlockUserForm](ctx)
	op := webop.StartWebOp(ctx, "web_user_block_change",
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin),
		attribute.Int64("blocker_id", blocker.ID),
		attribute.Bool("blocker_is_org", blocker.IsOrganization()),
		attribute.String("block_action_requested", form.Action),
		attribute.Int64("block_note_length_requested", int64(len(form.Note))),
	)
	defer op.End()
	if blocker.IsOrganization() {
		if isOwner, err := org_model.IsOrganizationOwner(ctx, blocker.ID, ctx.Doer.ID); err != nil {
			op.Error(err)
		} else {
			op.SetWebAttrs(attribute.Bool("actor_is_org_owner", isOwner))
		}
	}
	if ctx.HasError() {
		op.Outcome("refused_form_invalid")
		ctx.JSONError(ctx.GetErrMsg())
		return
	}

	err := blockedUsersPost(ctx, op, form, blocker)
	if err == nil {
		op.Outcome("done")
		setBlockAfter(ctx, op, blocker.ID, form.Blockee)
		ctx.JSONRedirect(redirect)
	} else if errTr := util.ErrorAsTranslatable(err); errTr != nil {
		op.Outcome("refused_invalid")
		ctx.JSONError(errTr.Translate(ctx.Locale))
	} else if errors.Is(err, util.ErrNotExist) {
		op.Outcome("refused_not_found")
		ctx.JSONError(ctx.Locale.Tr("error.not_found"))
	} else {
		op.Fail(err)
		ctx.ServerError("BlockedUsersPost", err)
	}
}

// setBlockAfter reads the block back after the change, apart from the code that wrote it.
func setBlockAfter(ctx *context.Context, op *webop.Op, blockerID int64, blockeeName string) {
	blockee, err := user_model.GetUserByName(ctx, blockeeName)
	if err != nil {
		op.Error(err)
		return
	}
	block, err := user_model.GetBlocking(ctx, blockerID, blockee.ID)
	switch {
	case err == nil:
		op.SetWebAttrs(attribute.Bool("block_exists_after", true), attribute.Int64("block_note_length_after", int64(len(block.Note))))
	case errors.Is(err, util.ErrNotExist):
		op.SetWebAttrs(attribute.Bool("block_exists_after", false))
	default:
		op.Error(err)
	}
}
