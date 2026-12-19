// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package security

import (
	"gitea.dev/models/auth"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/setting"
	"gitea.dev/routers/web/webop"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
)

// startTwoFactorOp opens the event of a TOTP change, with the enrollment it found; the deferred end records the one it left.
func startTwoFactorOp(ctx *context.Context, action string) *webop.Op {
	op := webop.StartWebOp(ctx, "web_settings_two_factor",
		attribute.String("two_factor_action", action),
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.Bool("mfa_management_disabled", user_model.IsFeatureDisabledWithLoginType(ctx.Doer, setting.UserFeatureManageMFA)),
	)
	enrolled, err := auth.HasTwoFactorByUID(ctx, ctx.Doer.ID)
	if err != nil {
		op.Error(err)
	} else {
		op.SetWebAttrs(attribute.Bool("totp_enrolled_before", enrolled))
	}
	return op
}

func endTwoFactorOp(ctx *context.Context, op *webop.Op) {
	enrolled, err := auth.HasTwoFactorByUID(ctx, ctx.Doer.ID)
	if err != nil {
		op.Error(err)
	} else {
		op.SetWebAttrs(attribute.Bool("totp_enrolled_after", enrolled))
	}
	op.End()
}
