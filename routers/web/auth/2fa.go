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
	"gitea.dev/modules/logika"
	"gitea.dev/modules/session"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/templates"
	"gitea.dev/modules/util"
	"gitea.dev/modules/web"
	"gitea.dev/services/audit"
	"gitea.dev/services/context"
	"gitea.dev/services/forms"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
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
	ctx.Data["Title"] = ctx.Tr("twofa")

	_, span := logika.Tracer.Start(ctx, "web_two_factor", trace.WithAttributes(
		attribute.String("two_factor_method", "totp"),
		attribute.Int("two_factor_code_length", len(form.Passcode)),
	))
	outcome := "error"
	defer func() {
		span.SetAttributes(attribute.String("outcome", outcome))
		span.End()
	}()

	// Ensure user is in a 2FA session.
	id, hasSession := ctx.Session.Get("twofaUid").(int64)
	span.SetAttributes(attribute.Bool("two_factor_session_present", hasSession))
	if !hasSession {
		outcome = "refused_no_session"
		ctx.ServerError("UserSignIn", errors.New("not in 2FA session"))
		return
	}
	span.SetAttributes(attribute.Int64("user_id", id))

	twofa, err := auth.GetTwoFactorByUID(ctx, id)
	if err != nil {
		logika.Fail(span, err)
		ctx.ServerError("UserSignIn", err)
		return
	}

	// Validate the passcode and atomically consume it to prevent reuse/replay.
	tfaResult, err := twofa.ValidateAndConsumeTOTP(ctx, form.Passcode)
	if err != nil {
		logika.Fail(span, err)
		ctx.ServerError("UserSignIn", err)
		return
	}
	span.SetAttributes(attribute.Bool("two_factor_code_valid", tfaResult == auth.TwoFactorResultValid),
		attribute.Bool("two_factor_too_many_attempts", tfaResult == auth.TwoFactorResultTooManyAttempts))

	if tfaResult == auth.TwoFactorResultValid {
		outcome = "signed_in"
		remember := ctx.Session.Get("twofaRemember").(bool) //nolint:forcetypeassert // must exist
		u, err := user_model.GetUserByID(ctx, id)
		if err != nil {
			outcome = "error"
			logika.Fail(span, err)
			ctx.ServerError("UserSignIn", err)
			return
		}

		if err = completePendingLinks(ctx, u); err != nil {
			outcome = "error"
			logika.Fail(span, err)
			ctx.ServerError("completePendingLinks", err)
			return
		}

		_ = ctx.Session.Set(session.KeyUserHasTwoFactorAuth, true)
		handleSignIn(ctx, u, remember)
		return
	}

	if u, err := user_model.GetUserByID(ctx, id); err == nil {
		audit.RecordAs(ctx, u, audit_model.UserAuthenticationFailTwoFactor, u)
		log.Warn("Failed authentication attempt for %s from %s: invalid two-factor passcode", u.Name, ctx.RemoteAddr())
	}
	outcome = util.Iif(tfaResult == auth.TwoFactorResultTooManyAttempts, "refused_too_many_attempts", "refused_code_invalid")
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
	ctx.Data["Title"] = ctx.Tr("twofa_scratch")

	_, span := logika.Tracer.Start(ctx, "web_two_factor", trace.WithAttributes(
		attribute.String("two_factor_method", "scratch"),
		attribute.Int("two_factor_code_length", len(form.Token)),
	))
	outcome := "error"
	defer func() {
		span.SetAttributes(attribute.String("outcome", outcome))
		span.End()
	}()

	// Ensure user is in a 2FA session.
	id, hasSession := ctx.Session.Get("twofaUid").(int64)
	span.SetAttributes(attribute.Bool("two_factor_session_present", hasSession))
	if !hasSession {
		outcome = "refused_no_session"
		ctx.ServerError("UserSignIn", errors.New("not in 2FA session"))
		return
	}
	span.SetAttributes(attribute.Int64("user_id", id))

	twofa, err := auth.GetTwoFactorByUID(ctx, id)
	if err != nil {
		logika.Fail(span, err)
		ctx.ServerError("UserSignIn", err)
		return
	}

	// Validate the passcode with the stored TOTP secret.
	scratchValid := twofa.VerifyScratchToken(form.Token)
	span.SetAttributes(attribute.Bool("two_factor_code_valid", scratchValid))
	if scratchValid {
		outcome = "signed_in"
		// Invalidate the scratch token.
		_, err = twofa.GenerateScratchToken()
		if err != nil {
			outcome = "error"
			logika.Fail(span, err)
			ctx.ServerError("UserSignIn", err)
			return
		}
		if err = auth.UpdateTwoFactor(ctx, twofa); err != nil {
			outcome = "error"
			logika.Fail(span, err)
			ctx.ServerError("UserSignIn", err)
			return
		}

		remember := ctx.Session.Get("twofaRemember").(bool) //nolint:forcetypeassert // must exist
		u, err := user_model.GetUserByID(ctx, id)
		if err != nil {
			outcome = "error"
			logika.Fail(span, err)
			ctx.ServerError("UserSignIn", err)
			return
		}

		if err = completePendingLinks(ctx, u); err != nil {
			outcome = "error"
			logika.Fail(span, err)
			ctx.ServerError("completePendingLinks", err)
			return
		}

		handleSignInFull(ctx, u, remember)
		if ctx.Written() {
			return
		}
		ctx.Flash.Info(ctx.Tr("auth.twofa_scratch_used"))
		ctx.Redirect(setting.AppSubURL + "/user/settings/security")
		return
	}

	outcome = "refused_code_invalid"
	ctx.RenderWithErrDeprecated(ctx.Tr("auth.twofa_scratch_token_incorrect"), tplTwofaScratch, forms.TwoFactorScratchAuthForm{})
}
