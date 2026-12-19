// Copyright 2017 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package auth

import (
	"errors"
	"net/http"
	"strings"

	"gitea.dev/models/auth"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/log"
	"gitea.dev/modules/session"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/templates"
	"gitea.dev/modules/util"
	"gitea.dev/modules/web"
	"gitea.dev/routers/web/webop"
	auth_service "gitea.dev/services/auth"
	"gitea.dev/services/auth/source/oauth2"
	"gitea.dev/services/context"
	"gitea.dev/services/externalaccount"
	"gitea.dev/services/forms"

	"go.opentelemetry.io/otel/attribute"
)

var tplLinkAccount templates.TplName = "user/auth/link_account"

func prepareLinkAccountPageData(ctx *context.Context) {
	// TODO Make insecure passwords optional for local accounts also, once email-based Second-Factor Auth is available
	ctx.Data["DisablePassword"] = !setting.Service.RequireExternalRegistrationPassword || setting.Service.AllowOnlyExternalRegistration

	ctx.Data["Title"] = ctx.Tr("link_account")
	ctx.Data["LinkAccountMode"] = true

	// use this to set the right link into the signIn and signUp templates in the link_account template
	ctx.Data["SignInLink"] = setting.AppSubURL + "/user/link_account_signin"
	ctx.Data["SignUpLink"] = setting.AppSubURL + "/user/link_account_signup"
	ctx.Data["ShowRegistrationButton"] = false
	ctx.Data["DisableRegistration"] = setting.Service.DisableRegistration

	prepareCommonAuthPageData(ctx, CommonAuthOptions{
		EnableCaptcha: setting.Service.EnableCaptcha && setting.Service.RequireExternalRegistrationCaptcha,
	})
}

// LinkAccount shows the page where the user can decide to login or create a new account
func LinkAccount(ctx *context.Context) {
	prepareLinkAccountPageData(ctx)

	linkAccountData := oauth2GetLinkAccountData(ctx)

	// If you'd like to quickly debug the "link account" page layout, just uncomment the blow line
	// Don't worry, when the below line exists, the lint won't pass: ineffectual assignment to gothUser (ineffassign)
	// linkAccountData = &LinkAccountData{authSource, gothUser} // intentionally use invalid data to avoid pass the registration check

	if linkAccountData == nil {
		// no account in session, so just redirect to the login page, then the user could restart the process
		ctx.Redirect(setting.AppSubURL + "/user/login")
		return
	}

	if missingFields, ok := linkAccountData.GothUser.RawData["__giteaAutoRegMissingFields"].([]string); ok {
		ctx.Data["AutoRegistrationFailedPrompt"] = ctx.Tr("auth.oauth_callback_unable_auto_reg", linkAccountData.GothUser.Provider, strings.Join(missingFields, ","))
	}

	uname, err := extractUserNameFromOAuth2(&linkAccountData.GothUser)
	if err != nil {
		ctx.ServerError("UserSignIn", err)
		return
	}
	email := linkAccountData.GothUser.Email
	ctx.Data["user_name"] = uname
	ctx.Data["email"] = email

	if email != "" {
		u, err := user_model.GetUserByEmail(ctx, email)
		if err != nil && !user_model.IsErrUserNotExist(err) {
			ctx.ServerError("UserSignIn", err)
			return
		}
		if u != nil {
			ctx.Data["user_exists"] = true
		}
	} else if uname != "" {
		u, err := user_model.GetUserByName(ctx, uname)
		if err != nil && !user_model.IsErrUserNotExist(err) {
			ctx.ServerError("UserSignIn", err)
			return
		}
		if u != nil {
			ctx.Data["user_exists"] = true
		}
	}

	ctx.HTML(http.StatusOK, tplLinkAccount)
}

func handleSignInError(ctx *context.Context, op *webop.Op, userName string, ptrForm any, tmpl templates.TplName, invoker string, err error) {
	if errors.Is(err, util.ErrNotExist) {
		op.Outcome("refused_bad_credentials")
		ctx.RenderWithErrDeprecated(ctx.Tr("form.username_password_incorrect"), tmpl, ptrForm)
	} else if errors.Is(err, util.ErrInvalidArgument) {
		op.Outcome("refused_bad_credentials")
		ctx.Data["user_exists"] = true
		ctx.RenderWithErrDeprecated(ctx.Tr("form.username_password_incorrect"), tmpl, ptrForm)
	} else if user_model.IsErrUserProhibitLogin(err) {
		op.Outcome("refused_login_prohibited")
		ctx.Data["user_exists"] = true
		log.Info("Failed authentication attempt for %s from %s: %v", userName, ctx.RemoteAddr(), err)
		ctx.Data["Title"] = ctx.Tr("auth.prohibit_login")
		ctx.HTML(http.StatusOK, "user/auth/prohibit_login")
	} else {
		op.Fail(err)
		ctx.ServerError(invoker, err)
	}
}

// LinkAccountPostSignIn handle the coupling of external account with another account using signIn
func LinkAccountPostSignIn(ctx *context.Context) {
	signInForm := web.GetForm[*forms.SignInForm](ctx)
	op := webop.StartWebOp(ctx, "auth_link_account_signin",
		attribute.String("login_name_kind", loginNameKind(signInForm.UserName)),
		attribute.Int64("password_length", int64(len(signInForm.Password))),
	)
	defer op.End()

	ctx.Data["LinkAccountModeSignIn"] = true

	prepareLinkAccountPageData(ctx)

	linkAccountData := oauth2GetLinkAccountData(ctx)
	if linkAccountData == nil {
		op.Outcome("refused_no_link_session")
		ctx.ServerError("UserSignIn", errors.New("not in LinkAccount session"))
		return
	}
	op.SetWebAttrs(attribute.Int64("auth_source_id", linkAccountData.AuthSourceID))

	if ctx.HasError() {
		op.Outcome("refused_form_invalid")
		ctx.HTML(http.StatusOK, tplLinkAccount)
		return
	}

	u, _, err := auth_service.UserSignIn(ctx, signInForm.UserName, signInForm.Password)
	if err != nil {
		handleSignInError(ctx, op, signInForm.UserName, &signInForm, tplLinkAccount, "UserLinkAccount", err)
		return
	}
	op.SetWebAttrs(attribute.Int64("user_id", u.ID))

	op.Outcome("linking")
	oauth2LinkAccount(ctx, u, linkAccountData, signInForm.Remember)
}

func oauth2LinkAccount(ctx *context.Context, u *user_model.User, linkAccountData *LinkAccountData, remember bool) {
	op := webop.StartWebOp(ctx, "auth_oauth2_link_account",
		attribute.Int64("auth_source_id", linkAccountData.AuthSourceID),
		attribute.Int64("user_id", u.ID),
		attribute.Bool("user_is_admin_before", u.IsAdmin),
	)
	defer func() {
		op.SetWebAttrs(attribute.Bool("user_is_admin_after", u.IsAdmin), attribute.Int64("session_user_id_after", sessionUserID(ctx)))
		op.End()
	}()
	oauth2SignInSync(ctx, op, linkAccountData.AuthSourceID, u, linkAccountData.GothUser)
	if ctx.Written() {
		return
	}

	// If this user is enrolled in 2FA, we can't sign the user in just yet.
	// Instead, redirect them to the 2FA authentication page.
	// We deliberately ignore the skip local 2fa setting here because we are linking to a previous user here
	hasTwoFactor, err := auth.HasTwoFactorOrWebAuthn(ctx, u.ID)
	if err != nil {
		op.Fail(err)
		ctx.ServerError("UserLinkAccount", err)
		return
	}
	op.SetWebAttrs(attribute.Bool("user_has_two_factor", hasTwoFactor))
	if !hasTwoFactor {
		if err := externalaccount.LinkAccountToUser(ctx, linkAccountData.AuthSourceID, u, linkAccountData.GothUser); err != nil {
			op.Fail(err)
			ctx.ServerError("UserLinkAccount", err)
			return
		}

		handleSignIn(ctx, u, remember)
		op.Outcome("linked_signed_in")
		return
	}

	if err := Oauth2SetLinkAccountData(ctx, *linkAccountData); err != nil {
		op.Fail(err)
		ctx.ServerError("Oauth2SetLinkAccountData", err)
		return
	}

	handleTwoFactorRequired(ctx, u, remember, map[string]any{
		"linkAccount":           true,
		session.KeySignInMethod: session.SignInMethodOAuth2,
	})
	op.Outcome("two_factor_required")
}

// LinkAccountPostRegister handle the creation of a new account for an external account using signUp
func LinkAccountPostRegister(ctx *context.Context) {
	form := web.GetForm[*forms.RegisterForm](ctx)
	op := webop.StartWebOp(ctx, "auth_link_account_register",
		attribute.Bool("registration_disabled", setting.Service.DisableRegistration),
		attribute.Bool("internal_registration_only", setting.Service.AllowOnlyInternalRegistration),
		attribute.Bool("external_registration_password_required", setting.Service.RequireExternalRegistrationPassword && !setting.Service.AllowOnlyExternalRegistration),
		attribute.Int64("password_length", int64(len(form.Password))),
		attribute.Int64("min_password_length", int64(setting.MinPasswordLength)),
		attribute.Bool("password_retype_matches", form.Password == form.Retype),
	)
	defer func() {
		op.SetWebAttrs(attribute.Int64("session_user_id_after", sessionUserID(ctx)))
		op.End()
	}()

	ctx.Data["LinkAccountModeRegister"] = true

	prepareLinkAccountPageData(ctx)

	linkAccountData := oauth2GetLinkAccountData(ctx)
	if linkAccountData == nil {
		op.Outcome("refused_no_link_session")
		ctx.ServerError("UserSignUp", errors.New("not in LinkAccount session"))
		return
	}
	op.SetWebAttrs(attribute.Int64("auth_source_id", linkAccountData.AuthSourceID))
	if ctx.HasError() {
		op.Outcome("refused_form_invalid")
		ctx.HTML(http.StatusOK, tplLinkAccount)
		return
	}

	if setting.Service.DisableRegistration || setting.Service.AllowOnlyInternalRegistration {
		op.Outcome("refused_registration_disabled")
		ctx.HTTPError(http.StatusForbidden)
		return
	}

	if setting.Service.EnableCaptcha && setting.Service.RequireExternalRegistrationCaptcha {
		context.VerifyCaptcha(ctx, tplLinkAccount, form)
		if ctx.Written() {
			op.Outcome("refused_captcha")
			return
		}
	}

	if !form.IsEmailDomainAllowed() {
		op.Outcome("refused_email_domain")
		ctx.RenderWithErrDeprecated(ctx.Tr("auth.email_domain_blacklisted"), tplLinkAccount, &form)
		return
	}

	if setting.Service.AllowOnlyExternalRegistration || !setting.Service.RequireExternalRegistrationPassword {
		// In user_model.User an empty password is classed as not set, so we set form.Password to empty.
		// Eventually the database should be changed to indicate "Second Factor"-enabled accounts
		// (accounts that do not introduce the security vulnerabilities of a password).
		// If a user decides to circumvent second-factor security, and purposefully create a password,
		// they can still do so using the "Recover Account" option.
		form.Password = ""
	} else {
		if (len(strings.TrimSpace(form.Password)) > 0 || len(strings.TrimSpace(form.Retype)) > 0) && form.Password != form.Retype {
			op.Outcome("refused_password_mismatch")
			ctx.Data["Err_Password"] = true
			ctx.RenderWithErrDeprecated(ctx.Tr("form.password_not_match"), tplLinkAccount, &form)
			return
		}
		if len(strings.TrimSpace(form.Password)) > 0 && len(form.Password) < setting.MinPasswordLength {
			op.Outcome("refused_password_too_short")
			ctx.Data["Err_Password"] = true
			ctx.RenderWithErrDeprecated(ctx.Tr("auth.password_too_short", setting.MinPasswordLength), tplLinkAccount, &form)
			return
		}
	}

	u := &user_model.User{
		Name:        form.UserName,
		Email:       form.Email,
		Passwd:      form.Password,
		LoginType:   auth.OAuth2,
		LoginSource: linkAccountData.AuthSourceID,
		LoginName:   linkAccountData.GothUser.UserID,
	}

	if !createAndHandleCreatedUser(ctx, tplLinkAccount, form, u, nil, linkAccountData) {
		// error already handled
		op.Outcome("stopped_at_account_create")
		return
	}
	op.SetWebAttrs(attribute.Int64("user_id", u.ID), attribute.Bool("user_is_admin_before", u.IsAdmin))
	defer func() { op.SetWebAttrs(attribute.Bool("user_is_admin_after", u.IsAdmin)) }()

	oauth2SignInSync(ctx, op, linkAccountData.AuthSourceID, u, linkAccountData.GothUser)
	if ctx.Written() {
		return
	}

	authSource, err := auth.GetSourceByID(ctx, linkAccountData.AuthSourceID)
	if err != nil {
		op.Fail(err)
		ctx.ServerError("GetSourceByID", err)
		return
	}
	source := auth.MustSourceCfg[*oauth2.Source](authSource)
	if err := syncGroupsToTeams(ctx, source, &linkAccountData.GothUser, u); err != nil {
		op.Fail(err)
		ctx.ServerError("SyncGroupsToTeams", err)
		return
	}

	handleSignIn(ctx, u, false)
	op.Outcome("signed_in")
}

func completePendingLinks(ctx *context.Context, user *user_model.User) (err error) {
	linkPending := ctx.Session.Get("linkAccount") != nil
	openIDPending, _ := ctx.Session.Get("openidPendingURI").(string)
	op := webop.StartWebOp(ctx, "auth_pending_links_complete",
		attribute.Int64("user_id", user.ID),
		attribute.Bool("external_link_pending", linkPending),
		attribute.Bool("openid_pending", openIDPending != ""),
	)
	defer func() {
		if err != nil {
			op.Fail(err)
		}
		op.End()
	}()
	if !linkPending && openIDPending == "" {
		op.Outcome("skipped_nothing_pending")
		return nil
	}
	if linkPending {
		linkData := oauth2GetLinkAccountData(ctx)
		if err := linkAccountFromContext(ctx, user); err != nil {
			return err
		}
		op.SetWebAttrs(attribute.Int64("external_link_user_id_after", externalLoginUserID(ctx, op, linkData.AuthSourceID, linkData.GothUser.UserID)))
	}
	if openIDPending != "" {
		before, err := user_model.GetUserOpenIDs(ctx, user.ID)
		if err != nil {
			return err
		}
		if err := openIDConnectFromContext(ctx, user); err != nil {
			return err
		}
		after, err := user_model.GetUserOpenIDs(ctx, user.ID)
		if err != nil {
			return err
		}
		op.SetWebAttrs(attribute.Int64("user_openids_before", int64(len(before))), attribute.Int64("user_openids_after", int64(len(after))),
			attribute.Bool("openid_pending_after", ctx.Session.Get("openidPendingURI") != nil))
	}
	op.Outcome("done")
	return nil
}

func linkAccountFromContext(ctx *context.Context, user *user_model.User) error {
	linkAccountData := oauth2GetLinkAccountData(ctx)
	if linkAccountData == nil {
		return errors.New("not in LinkAccount session")
	}
	return externalaccount.LinkAccountToUser(ctx, linkAccountData.AuthSourceID, user, linkAccountData.GothUser)
}
