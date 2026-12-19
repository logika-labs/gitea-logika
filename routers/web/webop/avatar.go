// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package webop

import (
	"errors"

	user_model "gitea.dev/models/user"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// StartAvatarOp opens web_avatar_manage for an avatar a site admin or an org owner changes for another account;
// an update's upload checks log beneath it as web_avatar_change.
func StartAvatarOp(ctx *context.Context, page, action string, targetID int64) *Op {
	attrs := []attribute.KeyValue{
		attribute.String("avatar_page", page),
		attribute.String("avatar_action", action),
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin),
		attribute.Int64("user_id", targetID),
	}
	if ctx.Org != nil && ctx.Org.Organization != nil {
		attrs = append(attrs, attribute.Bool("actor_is_org_owner", ctx.Org.IsOwner))
	}
	_, span := tracer.Start(ctx, "web_avatar_manage", trace.WithAttributes(attrs...))
	return &Op{ctx: ctx, span: span}
}

// EndAvatarOp names the outcome from the write's error and reads the account back.
// UpdateAvatarSetting returns its refusals (too large, not an image) unwrapped and wraps every lower error.
func EndAvatarOp(ctx *context.Context, op *Op, uid int64, err error, refusable bool) {
	switch {
	case err == nil:
		op.Outcome("done")
	case refusable && errors.Unwrap(err) == nil:
		op.Outcome("refused_invalid_image")
	default:
		op.Fail(err)
	}
	stored, getErr := user_model.GetUserByID(ctx, uid)
	if getErr != nil {
		op.Error(getErr)
		return
	}
	op.span.SetAttributes(attribute.Bool("use_custom_avatar_after", stored.UseCustomAvatar), attribute.Bool("avatar_hash_set", stored.Avatar != ""))
}
