// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package auth

import (
	"errors"
	"net/http"

	audit_model "gitea.dev/models/audit"
	"gitea.dev/models/auth"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/auth/password"
	"gitea.dev/modules/log"
	"gitea.dev/modules/optional"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/templates"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"
	"gitea.dev/modules/web"
	"gitea.dev/routers/common"
	"gitea.dev/routers/web/webop"
	"gitea.dev/services/audit"
	"gitea.dev/services/context"
	"gitea.dev/services/forms"
	"gitea.dev/services/mailer"
	user_service "gitea.dev/services/user"

	"go.opentelemetry.io/otel/attribute"
)

var (
	// tplMustChangePassword template for updating a user's password
	tplMustChangePassword templates.TplName = "user/auth/change_passwd"
	tplForgotPassword     templates.TplName = "user/auth/forgot_passwd"
	tplResetPassword      templates.TplName = "user/auth/reset_passwd"
)

// ForgotPasswd render the forget password page
func ForgotPasswd(ctx *context.Context) {
	ctx.Data["Title"] = ctx.Tr("auth.forgot_password_title")

	if setting.MailService == nil {
		log.Warn("no mail service configured")
		ctx.Data["IsResetDisable"] = true
		ctx.HTML(http.StatusOK, tplForgotPassword)
		return
	}

	ctx.Data["Email"] = ctx.FormString("email")

	ctx.Data["IsResetRequest"] = true
	ctx.HTML(http.StatusOK, tplForgotPassword)
}

// ForgotPasswdPost response for forget password request
func ForgotPasswdPost(ctx *context.Context) {
	op := webop.StartWebOp(ctx, "auth_password_reset_request", attribute.Bool("mail_service_enabled", setting.MailService != nil))
	defer op.End()
	ctx.Data["Title"] = ctx.Tr("auth.forgot_password_title")

	if setting.MailService == nil {
		op.Outcome("refused_mail_disabled")
		ctx.NotFound(nil)
		return
	}
	ctx.Data["IsResetRequest"] = true

	email := ctx.FormString("email")
	ctx.Data["Email"] = email

	u, err := user_model.GetUserByEmail(ctx, email)
	if err == nil && !u.IsIndividual() {
		op.SetWebAttrs(attribute.Int64("user_id", u.ID), attribute.Bool("user_is_individual", false))
		err = user_model.ErrUserNotExist{}
	}
	if err != nil {
		if user_model.IsErrUserNotExist(err) {
			op.Outcome("skipped_no_such_user")
			ctx.Data["ResetPwdCodeLives"] = timeutil.MinutesToFriendly(setting.Service.ResetPwdCodeLives, ctx.Locale)
			ctx.Data["IsResetSent"] = true
			ctx.HTML(http.StatusOK, tplForgotPassword)
			return
		}

		op.Fail(err)
		ctx.ServerError("user.ResetPasswd(check existence)", err)
		return
	}
	op.SetWebAttrs(attribute.Int64("user_id", u.ID), attribute.Bool("user_is_individual", true), attribute.Int64("user_login_type", int64(u.LoginType)))

	if !u.IsLocal() && !u.IsOAuth2() {
		op.Outcome("refused_non_local_account")
		ctx.Data["Err_Email"] = true
		ctx.RenderWithErrDeprecated(ctx.Tr("auth.non_local_account"), tplForgotPassword, nil)
		return
	}

	if ctx.Cache.IsExist("MailResendLimit_" + u.LowerName) {
		op.Outcome("refused_resend_limit")
		ctx.Data["ResendLimited"] = true
		ctx.HTML(http.StatusOK, tplForgotPassword)
		return
	}

	mailer.SendResetPasswordMail(u)

	// the request is unauthenticated, so the affected account is the only actor
	// we can name; the recorded IP address carries the forensic signal
	audit.RecordAs(ctx, u, audit_model.UserPasswordResetRequest, u)

	if err = ctx.Cache.Put("MailResendLimit_"+u.LowerName, u.LowerName, 180); err != nil {
		op.Error(err)
		log.Error("Set cache(MailResendLimit) fail: %v", err)
	}

	op.Outcome("reset_mail_queued")
	ctx.Data["ResetPwdCodeLives"] = timeutil.MinutesToFriendly(setting.Service.ResetPwdCodeLives, ctx.Locale)
	ctx.Data["IsResetSent"] = true
	ctx.HTML(http.StatusOK, tplForgotPassword)
}

func commonResetPassword(ctx *context.Context, op *webop.Op) (*user_model.User, *auth.TwoFactor) {
	code := ctx.FormString("code")
	op.SetWebAttrs(attribute.Bool("code_present", code != ""), attribute.Int64("reset_code_length", int64(len(code))))

	ctx.Data["Title"] = ctx.Tr("auth.reset_password")
	ctx.Data["Code"] = code

	if nil != ctx.Doer {
		op.SetWebAttrs(attribute.Int64("actor_id", ctx.Doer.ID))
		ctx.Data["user_signed_in"] = true
	}

	if len(code) == 0 {
		op.Outcome("refused_invalid_code")
		ctx.Flash.Error(ctx.Tr("auth.invalid_code_forgot_password", setting.AppSubURL+"/user/forgot_password"), true)
		return nil, nil
	}

	// Fail early, don't frustrate the user
	u := user_model.VerifyUserTimeLimitCode(ctx, &user_model.TimeLimitCodeOptions{Purpose: user_model.TimeLimitCodeResetPassword}, code)
	if u == nil {
		op.Outcome("refused_invalid_code")
		ctx.Flash.Error(ctx.Tr("auth.invalid_code_forgot_password", setting.AppSubURL+"/user/forgot_password"), true)
		return nil, nil
	}
	op.SetWebAttrs(attribute.Int64("user_id", u.ID))

	twofa, err := auth.GetTwoFactorByUID(ctx, u.ID)
	if err != nil {
		if !auth.IsErrTwoFactorNotEnrolled(err) {
			op.Fail(err)
			ctx.HTTPError(http.StatusInternalServerError, "CommonResetPassword", err.Error())
			return nil, nil
		}
	} else {
		ctx.Data["has_two_factor"] = true
		ctx.Data["scratch_code"] = ctx.FormBool("scratch_code")
	}
	op.SetWebAttrs(attribute.Bool("user_has_totp", twofa != nil))

	// Show the user that they are affecting the account that they intended to
	ctx.Data["user_email"] = u.Email

	if nil != ctx.Doer && u.ID != ctx.Doer.ID {
		op.Outcome("refused_wrong_user")
		ctx.Flash.Error(ctx.Tr("auth.reset_password_wrong_user", ctx.Doer.Email, u.Email), true)
		return nil, nil
	}

	return u, twofa
}

// ResetPasswd render the account recovery page
func ResetPasswd(ctx *context.Context) {
	op := webop.StartWebOp(ctx, "auth_password_reset_form")
	defer op.End()
	ctx.Data["IsResetForm"] = true

	if u, _ := commonResetPassword(ctx, op); u != nil {
		op.Outcome("form_shown")
	}
	if ctx.Written() {
		return
	}

	ctx.HTML(http.StatusOK, tplResetPassword)
}

// ResetPasswdPost response from account recovery request
func ResetPasswdPost(ctx *context.Context) {
	op := webop.StartWebOp(ctx, "auth_password_reset",
		attribute.Int64("password_length", int64(len(ctx.FormString("password")))),
		attribute.Int64("min_password_length", int64(setting.MinPasswordLength)),
		attribute.Bool("scratch_code_used", ctx.FormBool("scratch_code")),
	)
	defer func() {
		op.SetWebAttrs(attribute.Int64("session_user_id_after", sessionUserID(ctx)))
		op.End()
	}()
	u, twofa := commonResetPassword(ctx, op)
	if ctx.Written() {
		return
	}

	if u == nil {
		// Flash error has been set
		ctx.HTML(http.StatusOK, tplResetPassword)
		return
	}

	// Handle two-factor
	regenerateScratchToken := false
	if twofa != nil {
		if ctx.FormBool("scratch_code") {
			if !twofa.VerifyScratchToken(ctx.FormString("token")) {
				op.Outcome("refused_invalid_scratch_token")
				ctx.Data["IsResetForm"] = true
				ctx.Data["Err_Token"] = true
				ctx.RenderWithErrDeprecated(ctx.Tr("auth.twofa_scratch_token_incorrect"), tplResetPassword, nil)
				return
			}
			regenerateScratchToken = true
		} else {
			passcode := ctx.FormString("passcode")
			tfaResult, err := twofa.ValidateAndConsumeTOTP(ctx, passcode)
			if err != nil {
				op.Fail(err)
				ctx.HTTPError(http.StatusInternalServerError, "ValidateAndConsumeTOTP", err.Error())
				return
			}
			op.SetWebAttrs(attribute.String("totp_result", totpResultName(tfaResult)))
			if tfaResult != auth.TwoFactorResultValid {
				op.Outcome("refused_invalid_passcode")
				log.Warn("Failed authentication attempt for %s from %s: invalid two-factor passcode", u.Name, ctx.RemoteAddr())
				ctx.Data["IsResetForm"] = true
				ctx.Data["Err_Passcode"] = true
				errMsg := ctx.Tr(util.Iif(tfaResult == auth.TwoFactorResultTooManyAttempts, "auth.twofa_too_many_attempts", "auth.twofa_passcode_incorrect"))
				ctx.RenderWithErrDeprecated(errMsg, tplResetPassword, nil)
				return
			}
		}
	}

	opts := &user_service.UpdateAuthOptions{
		Password:           optional.Some(ctx.FormString("password")),
		MustChangePassword: optional.Some(false),
	}
	if err := user_service.UpdateAuth(ctx, u, opts); err != nil {
		ctx.Data["IsResetForm"] = true
		ctx.Data["Err_Password"] = true
		op.Outcome(passwordUpdateRefusal(op, err))
		switch {
		case errors.Is(err, password.ErrMinLength):
			ctx.RenderWithErrDeprecated(ctx.Tr("auth.password_too_short", setting.MinPasswordLength), tplResetPassword, nil)
		case errors.Is(err, password.ErrComplexity):
			ctx.RenderWithErrDeprecated(password.BuildComplexityError(ctx.Locale), tplResetPassword, nil)
		case errors.Is(err, password.ErrIsPwned):
			ctx.RenderWithErrDeprecated(ctx.Tr("auth.password_pwned", "https://haveibeenpwned.com/Passwords"), tplResetPassword, nil)
		case password.IsErrIsPwnedRequest(err):
			ctx.RenderWithErrDeprecated(ctx.Tr("auth.password_pwned_err"), tplResetPassword, nil)
		default:
			ctx.ServerError("UpdateAuth", err)
		}
		return
	}
	op.SetWebAttrs(attribute.Bool("password_changed", true))

	log.Trace("User password reset: %s", u.Name)
	ctx.Data["IsResetFailed"] = true
	remember := len(ctx.FormString("remember")) != 0

	if regenerateScratchToken {
		// Invalidate the scratch token.
		_, err := twofa.GenerateScratchToken()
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

		handleSignInFull(ctx, u, remember)
		if ctx.Written() {
			return
		}
		op.Outcome("signed_in")
		ctx.Flash.Info(ctx.Tr("auth.twofa_scratch_used"))
		ctx.Redirect(setting.AppSubURL + "/user/settings/security")
		return
	}

	// the reset form only carries a TOTP field, so a WebAuthn-only user finishes on its own page
	if twofa == nil {
		hasWebAuthn, err := auth.HasWebAuthnRegistrationsByUID(ctx, u.ID)
		if err != nil {
			op.Fail(err)
			ctx.ServerError("HasWebAuthnRegistrationsByUID", err)
			return
		}
		op.SetWebAttrs(attribute.Bool("user_has_webauthn", hasWebAuthn))
		if hasWebAuthn {
			handleTwoFactorRequired(ctx, u, remember, nil)
			op.Outcome("two_factor_required")
			return
		}
	}

	handleSignIn(ctx, u, remember)
	op.Outcome("signed_in")
}

// passwordUpdateRefusal names a refused password change; a failed breach lookup is ours, so it fails the event.
func passwordUpdateRefusal(op *webop.Op, err error) string {
	switch {
	case errors.Is(err, password.ErrMinLength):
		return "refused_password_too_short"
	case errors.Is(err, password.ErrComplexity):
		return "refused_password_complexity"
	case errors.Is(err, password.ErrIsPwned):
		return "refused_password_pwned"
	default:
		op.Fail(err)
		return "failed"
	}
}

// MustChangePassword renders the page to change a user's password
func MustChangePassword(ctx *context.Context) {
	ctx.Data["Title"] = ctx.Tr("auth.must_change_password")
	ctx.Data["ChangePasscodeLink"] = setting.AppSubURL + "/user/settings/change_password"
	ctx.Data["MustChangePassword"] = true
	ctx.HTML(http.StatusOK, tplMustChangePassword)
}

// MustChangePasswordPost response for updating a user's password after their
// account was created by an admin
func MustChangePasswordPost(ctx *context.Context) {
	form := web.GetForm[*forms.MustChangePasswordForm](ctx)
	op := webop.StartWebOp(ctx, "auth_must_change_password",
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.Bool("actor_must_change_password", ctx.Doer.MustChangePassword),
		attribute.Int64("password_length", int64(len(form.Password))),
		attribute.Int64("min_password_length", int64(setting.MinPasswordLength)),
		attribute.Bool("password_retype_matches", form.Password == form.Retype),
	)
	defer func() {
		op.SetWebAttrs(attribute.Bool("actor_must_change_password_after", ctx.Doer.MustChangePassword))
		op.End()
	}()
	ctx.Data["Title"] = ctx.Tr("auth.must_change_password")
	ctx.Data["ChangePasscodeLink"] = setting.AppSubURL + "/user/settings/change_password"
	if ctx.HasError() {
		op.Outcome("refused_form_invalid")
		ctx.HTML(http.StatusOK, tplMustChangePassword)
		return
	}

	if !common.CheckSignedInUser(ctx.Doer, ctx.Session).NeedChangePassword {
		op.Outcome("refused_not_required")
		log.Debug("User %s attempted to access the must change password page, but they are not required to change their password", ctx.Doer.Name)
		ctx.NotFound(nil)
		return
	}

	if form.Password != form.Retype {
		op.Outcome("refused_password_mismatch")
		ctx.Data["Err_Password"] = true
		ctx.RenderWithErrDeprecated(ctx.Tr("form.password_not_match"), tplMustChangePassword, &form)
		return
	}

	opts := &user_service.UpdateAuthOptions{
		Password:           optional.Some(form.Password),
		MustChangePassword: optional.Some(false),
	}
	if err := user_service.UpdateAuth(ctx, ctx.Doer, opts); err != nil {
		op.Outcome(passwordUpdateRefusal(op, err))
		switch {
		case errors.Is(err, password.ErrMinLength):
			ctx.Data["Err_Password"] = true
			ctx.RenderWithErrDeprecated(ctx.Tr("auth.password_too_short", setting.MinPasswordLength), tplMustChangePassword, &form)
		case errors.Is(err, password.ErrComplexity):
			ctx.Data["Err_Password"] = true
			ctx.RenderWithErrDeprecated(password.BuildComplexityError(ctx.Locale), tplMustChangePassword, &form)
		case errors.Is(err, password.ErrIsPwned):
			ctx.Data["Err_Password"] = true
			ctx.RenderWithErrDeprecated(ctx.Tr("auth.password_pwned", "https://haveibeenpwned.com/Passwords"), tplMustChangePassword, &form)
		case password.IsErrIsPwnedRequest(err):
			ctx.Data["Err_Password"] = true
			ctx.RenderWithErrDeprecated(ctx.Tr("auth.password_pwned_err"), tplMustChangePassword, &form)
		default:
			ctx.ServerError("UpdateAuth", err)
		}
		return
	}

	op.Outcome("changed")
	ctx.Flash.Success(ctx.Tr("settings.change_password_success"))

	log.Trace("User updated password: %s", ctx.Doer.Name)

	redirectAfterAuth(ctx)
}
