// Copyright 2017 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package auth

import (
	"errors"
	"net/http"
	"net/url"

	auth_model "gitea.dev/models/auth"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/auth/openid"
	"gitea.dev/modules/log"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/templates"
	"gitea.dev/modules/util"
	"gitea.dev/modules/web"
	"gitea.dev/routers/web/webop"
	"gitea.dev/services/auth"
	"gitea.dev/services/context"
	"gitea.dev/services/forms"

	"go.opentelemetry.io/otel/attribute"
)

const (
	tplSignInOpenID templates.TplName = "user/auth/signin_openid"
	tplConnectOID   templates.TplName = "user/auth/signup_openid_connect"
	tplSignUpOID    templates.TplName = "user/auth/signup_openid_register"
)

// the OpenID is attached only after the second factor passed, so a stolen password cannot leave one behind
func openIDRequireTwoFactor(ctx *context.Context, u *user_model.User, remember bool, pendingURI string) {
	hasTwoFactor, err := auth_model.HasTwoFactorOrWebAuthn(ctx, u.ID)
	if err != nil {
		ctx.ServerError("HasTwoFactorOrWebAuthn", err)
		return
	}
	if !hasTwoFactor {
		return
	}
	handleTwoFactorRequired(ctx, u, remember, map[string]any{"openidPendingURI": pendingURI})
}

func openIDConnectFromContext(ctx *context.Context, u *user_model.User) error {
	uri, _ := ctx.Session.Get("openidPendingURI").(string)
	if uri == "" {
		return nil
	}
	if err := ctx.Session.Delete("openidPendingURI"); err != nil {
		return err
	}
	if err := user_model.AddUserOpenID(ctx, &user_model.UserOpenID{UID: u.ID, URI: uri}); err != nil {
		if !user_model.IsErrOpenIDAlreadyUsed(err) {
			return err
		}
		ctx.Flash.Error(ctx.Tr("form.openid_been_used", uri))
	}
	return nil
}

// SignInOpenID render sign in page
func SignInOpenID(ctx *context.Context) {
	ctx.Data["Title"] = ctx.Tr("sign_in")

	if ctx.FormString("openid.return_to") != "" {
		signInOpenIDVerify(ctx)
		return
	}

	if performAutoLogin(ctx) {
		return
	}

	ctx.Data["PageIsSignIn"] = true
	ctx.Data["PageIsLoginOpenID"] = true
	ctx.HTML(http.StatusOK, tplSignInOpenID)
}

// Check if the given OpenID URI is allowed by blacklist/whitelist
func allowedOpenIDURI(op *webop.Op, uri string) (err error) {
	var allowMatches, blockMatches int64
	for _, pat := range setting.Service.OpenIDWhitelist {
		if pat.MatchString(uri) {
			allowMatches++
		}
	}
	for _, pat := range setting.Service.OpenIDBlacklist {
		if pat.MatchString(uri) {
			blockMatches++
		}
	}
	op.SetWebAttrs(attribute.Int64("openid_allowlist_matches", allowMatches), attribute.Int64("openid_blocklist_matches", blockMatches), attribute.Int64("openid_uri_length", int64(len(uri))))

	// In case a Whitelist is present, URI must be in it
	// in order to be accepted
	if len(setting.Service.OpenIDWhitelist) != 0 {
		if allowMatches > 0 {
			return nil
		}
		// must match one of this or be refused
		return errors.New("URI not allowed by whitelist")
	}

	// A blacklist match expliclty forbids
	if blockMatches > 0 {
		return errors.New("URI forbidden by blacklist")
	}

	return nil
}

// SignInOpenIDPost response for openid sign in request
func SignInOpenIDPost(ctx *context.Context) {
	form := web.GetForm[*forms.SignInOpenIDForm](ctx)
	op := webop.StartWebOp(ctx, "auth_openid_signin_start",
		attribute.Int64("openid_allowlist_size", int64(len(setting.Service.OpenIDWhitelist))),
		attribute.Int64("openid_blocklist_size", int64(len(setting.Service.OpenIDBlacklist))),
	)
	defer op.End()
	ctx.Data["Title"] = ctx.Tr("sign_in")
	ctx.Data["PageIsSignIn"] = true
	ctx.Data["PageIsLoginOpenID"] = true

	if ctx.HasError() {
		op.Outcome("refused_form_invalid")
		ctx.HTML(http.StatusOK, tplSignInOpenID)
		return
	}

	id, err := openid.Normalize(form.Openid)
	if err != nil {
		op.Outcome("refused_invalid_uri")
		ctx.RenderWithErrDeprecated(err.Error(), tplSignInOpenID, &form)
		return
	}
	form.Openid = id

	log.Trace("OpenID uri: " + id)

	err = allowedOpenIDURI(op, id)
	if err != nil {
		op.Outcome("refused_uri_not_allowed")
		ctx.RenderWithErrDeprecated(err.Error(), tplSignInOpenID, &form)
		return
	}

	redirectTo := setting.AppURL + "user/login/openid"
	url, err := openid.RedirectURL(id, redirectTo, setting.AppURL)
	if err != nil {
		op.Error(err) // discovery of the user's provider failed: theirs or the network's, shown as a refusal
		op.Outcome("refused_provider_discovery_failed")
		log.Error("Error in OpenID redirect URL: %s, %v", redirectTo, err.Error())
		ctx.RenderWithErrDeprecated("Unable to find OpenID provider in "+redirectTo, tplSignInOpenID, &form)
		return
	}

	// Request optional nickname and email info
	// NOTE: change to `openid.sreg.required` to require it
	url += "&openid.ns.sreg=http%3A%2F%2Fopenid.net%2Fextensions%2Fsreg%2F1.1"
	url += "&openid.sreg.optional=nickname%2Cemail"

	log.Trace("Form-passed openid-remember: %t", form.Remember)

	if err := ctx.Session.Set("openid_signin_remember", form.Remember); err != nil {
		op.Error(err)
		log.Error("SignInOpenIDPost: Could not set openid_signin_remember in session: %v", err)
	}
	if err := ctx.Session.Release(); err != nil {
		op.Error(err)
		log.Error("SignInOpenIDPost: Unable to save changes to the session: %v", err)
	}

	op.Outcome("redirected_to_provider")
	ctx.Redirect(url)
}

// signInOpenIDVerify handles response from OpenID provider
func signInOpenIDVerify(ctx *context.Context) {
	op := webop.StartWebOp(ctx, "auth_openid_verify",
		attribute.Bool("openid_signup_enabled", setting.Service.EnableOpenIDSignUp),
		attribute.Bool("internal_registration_only", setting.Service.AllowOnlyInternalRegistration),
	)
	defer func() {
		op.SetWebAttrs(attribute.Int64("session_user_id_after", sessionUserID(ctx)))
		op.End()
	}()
	log.Trace("Incoming call to: %s", ctx.Req.URL.String())

	fullURL := setting.AppURL + ctx.Req.URL.String()[1:]
	log.Trace("Full URL: %s", fullURL)

	id, err := openid.Verify(fullURL)
	if err != nil {
		op.Outcome("refused_verification_failed")
		ctx.RenderWithErrDeprecated(err.Error(), tplSignInOpenID, &forms.SignInOpenIDForm{
			Openid: id,
		})
		return
	}

	log.Trace("Verified ID: %s", id)

	/* Now we should seek for the user and log him in, or prompt
	 * to register if not found */

	u, err := user_model.GetUserByOpenID(ctx, id)
	if err != nil {
		if !user_model.IsErrUserNotExist(err) {
			op.Fail(err)
			ctx.RenderWithErrDeprecated(err.Error(), tplSignInOpenID, &forms.SignInOpenIDForm{
				Openid: id,
			})
			return
		}
		log.Error("signInOpenIDVerify: %v", err)
	}
	op.SetWebAttrs(attribute.Bool("user_found_by_openid", u != nil))
	if u != nil {
		op.SetWebAttrs(attribute.Int64("user_id", u.ID))
		log.Trace("User exists, logging in")
		remember, _ := ctx.Session.Get("openid_signin_remember").(bool)
		log.Trace("Session stored openid-remember: %t", remember)
		openIDRequireTwoFactor(ctx, u, remember, "")
		if ctx.Written() {
			op.Outcome("two_factor_required")
			return
		}
		handleSignIn(ctx, u, remember)
		op.Outcome("signed_in")
		return
	}

	log.Trace("User with openid: %s does not exist, should connect or register", id)

	parsedURL, err := url.Parse(fullURL)
	if err != nil {
		op.Outcome("refused_invalid_callback_url")
		ctx.RenderWithErrDeprecated(err.Error(), tplSignInOpenID, &forms.SignInOpenIDForm{
			Openid: id,
		})
		return
	}
	values, err := url.ParseQuery(parsedURL.RawQuery)
	if err != nil {
		op.Outcome("refused_invalid_callback_url")
		ctx.RenderWithErrDeprecated(err.Error(), tplSignInOpenID, &forms.SignInOpenIDForm{
			Openid: id,
		})
		return
	}
	email := values.Get("openid.sreg.email")
	nickname := values.Get("openid.sreg.nickname")

	log.Trace("User has email=%s and nickname=%s", email, nickname)

	if email != "" {
		u, err = user_model.GetUserByEmail(ctx, email)
		if err != nil {
			if !user_model.IsErrUserNotExist(err) {
				op.Fail(err)
				ctx.RenderWithErrDeprecated(err.Error(), tplSignInOpenID, &forms.SignInOpenIDForm{
					Openid: id,
				})
				return
			}
			log.Error("signInOpenIDVerify: %v", err)
		}
		if u != nil {
			log.Trace("Local user %s has OpenID provided email %s", u.LowerName, email)
		}
	}

	if u == nil && nickname != "" {
		u, _ = user_model.GetUserByName(ctx, nickname)
		if err != nil {
			if !user_model.IsErrUserNotExist(err) {
				op.Fail(err)
				ctx.RenderWithErrDeprecated(err.Error(), tplSignInOpenID, &forms.SignInOpenIDForm{
					Openid: id,
				})
				return
			}
		}
		if u != nil {
			log.Trace("Local user %s has OpenID provided nickname %s", u.LowerName, nickname)
		}
	}

	if u != nil {
		nickname = u.LowerName
	}
	if err := regenerateSession(ctx, map[string]any{
		"openid_verified_uri":        id,
		"openid_determined_email":    email,
		"openid_determined_username": nickname,
	}); err != nil {
		op.Fail(err)
		ctx.ServerError("updateSession", err)
		return
	}

	op.SetWebAttrs(attribute.Bool("local_user_matched_by_email_or_nickname", u != nil))
	if u != nil || !setting.Service.EnableOpenIDSignUp || setting.Service.AllowOnlyInternalRegistration {
		op.Outcome("connect_offered")
		ctx.Redirect(setting.AppSubURL + "/user/openid/connect")
	} else {
		op.Outcome("register_offered")
		ctx.Redirect(setting.AppSubURL + "/user/openid/register")
	}
}

func prepareConnectOpenIDPageData(ctx *context.Context) (oid string) {
	oid, _ = ctx.Session.Get("openid_verified_uri").(string)
	if oid == "" {
		ctx.Redirect(setting.AppSubURL + "/user/login/openid")
		return ""
	}
	ctx.Data["Title"] = "OpenID connect"
	ctx.Data["PageIsSignIn"] = true
	ctx.Data["PageIsOpenIDConnect"] = true
	ctx.Data["OpenID"] = oid
	prepareCommonAuthPageData(ctx, CommonAuthOptions{EnableCaptcha: false})
	return oid
}

// ConnectOpenID shows a form to connect an OpenID URI to an existing account
func ConnectOpenID(ctx *context.Context) {
	oid := prepareConnectOpenIDPageData(ctx)
	if oid == "" {
		return
	}
	userName, _ := ctx.Session.Get("openid_determined_username").(string)
	if userName != "" {
		ctx.Data["user_name"] = userName
	}
	ctx.HTML(http.StatusOK, tplConnectOID)
}

// ConnectOpenIDPost handles submission of a form to connect an OpenID URI to an existing account
func ConnectOpenIDPost(ctx *context.Context) {
	form := web.GetForm[*forms.ConnectOpenIDForm](ctx)
	op := webop.StartWebOp(ctx, "auth_openid_connect", attribute.String("login_name_kind", loginNameKind(form.UserName)))
	defer func() {
		op.SetWebAttrs(attribute.Int64("session_user_id_after", sessionUserID(ctx)))
		op.End()
	}()
	oid := prepareConnectOpenIDPageData(ctx)
	if oid == "" {
		op.Outcome("refused_no_openid_session")
		return
	}

	u, _, err := auth.UserSignIn(ctx, form.UserName, form.Password)
	if err != nil {
		handleSignInError(ctx, op, form.UserName, &form, tplConnectOID, "ConnectOpenIDPost", err)
		return
	}
	op.SetWebAttrs(attribute.Int64("user_id", u.ID))

	remember, _ := ctx.Session.Get("openid_signin_remember").(bool)
	openIDRequireTwoFactor(ctx, u, remember, oid)
	if ctx.Written() {
		op.Outcome("two_factor_required")
		return
	}

	userOID := &user_model.UserOpenID{UID: u.ID, URI: oid}
	if err := user_model.AddUserOpenID(ctx, userOID); err != nil {
		if user_model.IsErrOpenIDAlreadyUsed(err) {
			op.Outcome("refused_openid_taken")
			ctx.RenderWithErrDeprecated(ctx.Tr("form.openid_been_used", oid), tplConnectOID, &form)
			return
		}
		op.Fail(err)
		ctx.ServerError("AddUserOpenID", err)
		return
	}

	ctx.Flash.Success(ctx.Tr("settings.add_openid_success"))
	handleSignIn(ctx, u, remember)
	op.Outcome("connected_signed_in")
}

func prepareRegisterOpenIDPageData(ctx *context.Context) (oid string) {
	oid, _ = ctx.Session.Get("openid_verified_uri").(string)
	if oid == "" {
		ctx.Redirect(setting.AppSubURL + "/user/login/openid")
		return ""
	}
	ctx.Data["Title"] = "OpenID signup"
	ctx.Data["PageIsSignIn"] = true
	ctx.Data["PageIsOpenIDRegister"] = true
	ctx.Data["OpenID"] = oid
	prepareCommonAuthPageData(ctx, CommonAuthOptions{
		EnableCaptcha: setting.Service.EnableCaptcha,
	})
	return oid
}

// RegisterOpenID shows a form to create a new user authenticated via an OpenID URI
func RegisterOpenID(ctx *context.Context) {
	oid := prepareRegisterOpenIDPageData(ctx)
	if oid == "" {
		return
	}

	userName, _ := ctx.Session.Get("openid_determined_username").(string)
	if userName != "" {
		ctx.Data["user_name"] = userName
	}
	email, _ := ctx.Session.Get("openid_determined_email").(string)
	if email != "" {
		ctx.Data["email"] = email
	}
	ctx.HTML(http.StatusOK, tplSignUpOID)
}

// RegisterOpenIDPost handles submission of a form to create a new user authenticated via an OpenID URI
func RegisterOpenIDPost(ctx *context.Context) {
	op := webop.StartWebOp(ctx, "auth_openid_register",
		attribute.Bool("openid_signup_enabled", setting.Service.EnableOpenIDSignUp),
		attribute.Bool("internal_registration_only", setting.Service.AllowOnlyInternalRegistration),
		attribute.Bool("captcha_required", setting.Service.EnableCaptcha),
	)
	defer func() {
		op.SetWebAttrs(attribute.Int64("session_user_id_after", sessionUserID(ctx)))
		op.End()
	}()
	oid := prepareRegisterOpenIDPageData(ctx)
	if oid == "" {
		op.Outcome("refused_no_openid_session")
		return
	}

	form := web.GetForm[*forms.SignUpOpenIDForm](ctx)

	if setting.Service.AllowOnlyInternalRegistration {
		op.Outcome("refused_registration_disabled")
		ctx.HTTPError(http.StatusForbidden)
		return
	}

	if setting.Service.EnableCaptcha {
		if err := ctx.Req.ParseForm(); err != nil {
			op.Outcome("refused_form_invalid")
			ctx.ServerError("", err)
			return
		}
		context.VerifyCaptcha(ctx, tplSignUpOID, form)
		op.SetWebAttrs(attribute.Bool("captcha_passed", !ctx.Written()))
	}

	length := max(setting.MinPasswordLength, 256)
	password := util.CryptoRandomString(int64(length))

	u := &user_model.User{
		Name:   form.UserName,
		Email:  form.Email,
		Passwd: password,
	}
	if !createUserInContext(ctx, tplSignUpOID, form, u, nil, nil) {
		// error already handled
		op.Outcome("refused_account_create")
		return
	}
	op.SetWebAttrs(attribute.Int64("user_id", u.ID))

	// add OpenID for the user
	userOID := &user_model.UserOpenID{UID: u.ID, URI: oid}
	if err := user_model.AddUserOpenID(ctx, userOID); err != nil {
		if user_model.IsErrOpenIDAlreadyUsed(err) {
			op.Outcome("refused_openid_taken")
			ctx.RenderWithErrDeprecated(ctx.Tr("form.openid_been_used", oid), tplSignUpOID, &form)
			return
		}
		op.Fail(err)
		ctx.ServerError("AddUserOpenID", err)
		return
	}

	if !handleUserCreated(ctx, u, nil) {
		// error already handled
		op.Outcome("created_pending_activation")
		return
	}

	remember, _ := ctx.Session.Get("openid_signin_remember").(bool)
	log.Trace("Session stored openid-remember: %t", remember)
	handleSignIn(ctx, u, remember)
	op.Outcome("signed_in")
}
