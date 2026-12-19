// Copyright 2017 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package auth

import (
	"errors"
	"net/http"

	audit_model "gitea.dev/models/audit"
	"gitea.dev/models/auth"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/log"
	"gitea.dev/modules/session"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/templates"
	"gitea.dev/modules/util"
	"gitea.dev/modules/web"
	"gitea.dev/routers/web/webop"
	"gitea.dev/services/audit"
	"gitea.dev/services/context"
	"gitea.dev/services/forms"

	"go.opentelemetry.io/otel/attribute"
)

var (
	tplTwofa        templates.TplName = "user/auth/twofa"
	tplTwofaScratch templates.TplName = "user/auth/twofa_scratch"
)

// TwoFactor shows the user a two-factor authentication page.
func TwoFactor(ctx *context.Context) {
	ctx.Data["Title"] = ctx.Tr("twofa")

	if performAutoLogin(ctx) {
		return
	}

	// Ensure user is in a 2FA session.
	if ctx.Session.Get("twofaUid") == nil {
		ctx.ServerError("UserSignIn", errors.New("not in 2FA session"))
		return
	}

	ctx.HTML(http.StatusOK, tplTwofa)
}

// TwoFactorPost validates a user's two-factor authentication token.
func TwoFactorPost(ctx *context.Context) {
	form := web.GetForm[*forms.TwoFactorAuthForm](ctx)
	op := webop.StartWebOp(ctx, "auth_two_factor_totp", attribute.Int64("passcode_length", int64(len(form.Passcode))))
	defer func() {
		op.SetWebAttrs(attribute.Int64("session_user_id_after", sessionUserID(ctx)))
		op.End()
	}()
	ctx.Data["Title"] = ctx.Tr("twofa")

	// Ensure user is in a 2FA session.
	id, hasSession := ctx.Session.Get("twofaUid").(int64)
	if !hasSession {
		op.Outcome("refused_no_pending_sign_in")
		ctx.ServerError("UserSignIn", errors.New("not in 2FA session"))
		return
	}
	op.SetWebAttrs(attribute.Int64("user_id", id))

	twofa, err := auth.GetTwoFactorByUID(ctx, id)
	if err != nil {
		op.Fail(err)
		ctx.ServerError("UserSignIn", err)
		return
	}

	// Validate the passcode and atomically consume it to prevent reuse/replay.
	tfaResult, err := twofa.ValidateAndConsumeTOTP(ctx, form.Passcode)
	if err != nil {
		op.Fail(err)
		ctx.ServerError("UserSignIn", err)
		return
	}
	op.SetWebAttrs(attribute.String("totp_result", totpResultName(tfaResult)))

	if tfaResult == auth.TwoFactorResultValid {
		remember := ctx.Session.Get("twofaRemember").(bool) //nolint:forcetypeassert // must exist
		u, err := user_model.GetUserByID(ctx, id)
		if err != nil {
			op.Fail(err)
			ctx.ServerError("UserSignIn", err)
			return
		}

		if err = completePendingLinks(ctx, u); err != nil {
			op.Fail(err)
			ctx.ServerError("completePendingLinks", err)
			return
		}

		_ = ctx.Session.Set(session.KeyUserHasTwoFactorAuth, true)
		handleSignIn(ctx, u, remember)
		op.Outcome("signed_in")
		return
	}
	op.Outcome("refused_invalid_passcode")

	if u, err := user_model.GetUserByID(ctx, id); err == nil {
		audit.RecordAs(ctx, u, audit_model.UserAuthenticationFailTwoFactor, u)
		log.Warn("Failed authentication attempt for %s from %s: invalid two-factor passcode", u.Name, ctx.RemoteAddr())
	}
	errMsg := ctx.Tr(util.Iif(tfaResult == auth.TwoFactorResultTooManyAttempts, "auth.twofa_too_many_attempts", "auth.twofa_passcode_incorrect"))
	ctx.RenderWithErrDeprecated(errMsg, tplTwofa, forms.TwoFactorAuthForm{})
}

// TwoFactorScratch shows the scratch code form for two-factor authentication.
func TwoFactorScratch(ctx *context.Context) {
	ctx.Data["Title"] = ctx.Tr("twofa_scratch")

	if performAutoLogin(ctx) {
		return
	}

	// Ensure user is in a 2FA session.
	if ctx.Session.Get("twofaUid") == nil {
		ctx.ServerError("UserSignIn", errors.New("not in 2FA session"))
		return
	}

	ctx.HTML(http.StatusOK, tplTwofaScratch)
}

// TwoFactorScratchPost validates and invalidates a user's two-factor scratch token.
func TwoFactorScratchPost(ctx *context.Context) {
	form := web.GetForm[*forms.TwoFactorScratchAuthForm](ctx)
	op := webop.StartWebOp(ctx, "auth_two_factor_scratch", attribute.Int64("scratch_token_length", int64(len(form.Token))))
	defer func() {
		op.SetWebAttrs(attribute.Int64("session_user_id_after", sessionUserID(ctx)))
		op.End()
	}()
	ctx.Data["Title"] = ctx.Tr("twofa_scratch")

	// Ensure user is in a 2FA session.
	id, hasSession := ctx.Session.Get("twofaUid").(int64)
	if !hasSession {
		op.Outcome("refused_no_pending_sign_in")
		ctx.ServerError("UserSignIn", errors.New("not in 2FA session"))
		return
	}
	op.SetWebAttrs(attribute.Int64("user_id", id))

	twofa, err := auth.GetTwoFactorByUID(ctx, id)
	if err != nil {
		op.Fail(err)
		ctx.ServerError("UserSignIn", err)
		return
	}

	// Validate the passcode with the stored TOTP secret.
	if twofa.VerifyScratchToken(form.Token) {
		scratchHashBefore := twofa.ScratchHash
		// Invalidate the scratch token.
		_, err = twofa.GenerateScratchToken()
		if err != nil {
			op.Fail(err)
			ctx.ServerError("UserSignIn", err)
			return
		}
		if err = auth.UpdateTwoFactor(ctx, twofa); err != nil {
			op.Fail(err)
			ctx.ServerError("UserSignIn", err)
			return
		}
		op.SetWebAttrs(attribute.Bool("scratch_token_replaced", twofa.ScratchHash != scratchHashBefore))

		remember := ctx.Session.Get("twofaRemember").(bool) //nolint:forcetypeassert // must exist
		u, err := user_model.GetUserByID(ctx, id)
		if err != nil {
			op.Fail(err)
			ctx.ServerError("UserSignIn", err)
			return
		}

		if err = completePendingLinks(ctx, u); err != nil {
			op.Fail(err)
			ctx.ServerError("completePendingLinks", err)
			return
		}

		handleSignInFull(ctx, u, remember)
		if ctx.Written() {
			return
		}
		op.Outcome("signed_in")
		ctx.Flash.Info(ctx.Tr("auth.twofa_scratch_used"))
		ctx.Redirect(setting.AppSubURL + "/user/settings/security")
		return
	}

	op.Outcome("refused_invalid_scratch_token")
	ctx.RenderWithErrDeprecated(ctx.Tr("auth.twofa_scratch_token_incorrect"), tplTwofaScratch, forms.TwoFactorScratchAuthForm{})
}

func totpResultName(r auth.TwoFactorResult) string {
	switch r {
	case auth.TwoFactorResultValid:
		return "valid"
	case auth.TwoFactorResultInvalid:
		return "invalid"
	case auth.TwoFactorResultTooManyAttempts:
		return "too_many_attempts"
	default:
		return "unknown"
	}
}
