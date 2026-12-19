// Copyright 2018 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package auth

import (
	"encoding/binary"
	"errors"
	"net/http"

	"gitea.dev/models/auth"
	user_model "gitea.dev/models/user"
	wa "gitea.dev/modules/auth/webauthn"
	"gitea.dev/modules/log"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/templates"
	"gitea.dev/routers/web/webop"
	"gitea.dev/services/context"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
	"go.opentelemetry.io/otel/attribute"
)

var tplWebAuthn templates.TplName = "user/auth/webauthn"

// WebAuthn shows the WebAuthn login page
func WebAuthn(ctx *context.Context) {
	ctx.Data["Title"] = ctx.Tr("twofa")

	if performAutoLogin(ctx) {
		return
	}

	// Ensure user is in a 2FA session.
	idSess, ok := ctx.Session.Get("twofaUid").(int64)
	if !ok {
		ctx.ServerError("UserSignIn", errors.New("not in WebAuthn session"))
		return
	}

	hasTwoFactor, err := auth.HasTwoFactorByUID(ctx, idSess)
	if err != nil {
		ctx.ServerError("HasTwoFactorByUID", err)
		return
	}

	ctx.Data["HasTwoFactor"] = hasTwoFactor

	ctx.HTML(http.StatusOK, tplWebAuthn)
}

// WebAuthnPasskeyAssertion submits a WebAuthn challenge for the passkey login to the browser
func WebAuthnPasskeyAssertion(ctx *context.Context) {
	op := webop.StartWebOp(ctx, "auth_webauthn_challenge", attribute.String("webauthn_flow", "passkey"), attribute.Bool("passkey_auth_enabled", setting.Service.EnablePasskeyAuth))
	defer op.End()
	if !setting.Service.EnablePasskeyAuth {
		op.Outcome("refused_passkeys_disabled")
		ctx.HTTPError(http.StatusForbidden)
		return
	}

	// a passkey is the only factor here
	assertion, sessionData, err := wa.WebAuthn.BeginDiscoverableLogin(webauthn.WithUserVerification(protocol.VerificationRequired))
	if err != nil {
		op.Fail(err)
		ctx.ServerError("webauthn.BeginDiscoverableLogin", err)
		return
	}

	if err := ctx.Session.Set("webauthnPasskeyAssertion", sessionData); err != nil {
		op.Fail(err)
		ctx.ServerError("Session.Set", err)
		return
	}

	op.Outcome("issued")
	ctx.JSON(http.StatusOK, assertion)
}

// WebAuthnPasskeyLogin handles the WebAuthn login process using a Passkey
func WebAuthnPasskeyLogin(ctx *context.Context) {
	op := webop.StartWebOp(ctx, "auth_passkey_signin", attribute.Bool("passkey_auth_enabled", setting.Service.EnablePasskeyAuth))
	defer func() {
		op.SetWebAttrs(attribute.Int64("session_user_id_after", sessionUserID(ctx)))
		op.End()
	}()
	if !setting.Service.EnablePasskeyAuth {
		op.Outcome("refused_passkeys_disabled")
		ctx.HTTPError(http.StatusForbidden)
		return
	}

	sessionData, okData := ctx.Session.Get("webauthnPasskeyAssertion").(*webauthn.SessionData)
	if !okData || sessionData == nil {
		op.Outcome("refused_no_challenge")
		ctx.ServerError("ctx.Session.Get", errors.New("not in WebAuthn session"))
		return
	}
	defer func() {
		_ = ctx.Session.Delete("webauthnPasskeyAssertion")
	}()

	// Validate the parsed response.

	// ParseCredentialRequestResponse+ValidateDiscoverableLogin equals to FinishDiscoverableLogin, but we need to ParseCredentialRequestResponse first to get flags
	var user *user_model.User
	parsedResponse, err := protocol.ParseCredentialRequestResponse(ctx.Req)
	if err != nil {
		// Failed authentication attempt.
		op.Outcome("refused_invalid_response")
		log.Info("Failed authentication attempt from %s: %v", ctx.RemoteAddr(), err)
		ctx.Status(http.StatusForbidden)
		return
	}
	cred, err := wa.WebAuthn.ValidateDiscoverableLogin(func(rawID, userHandle []byte) (webauthn.User, error) {
		userID, n := binary.Varint(userHandle)
		if n <= 0 {
			return nil, errors.New("invalid rawID")
		}

		var err error
		user, err = user_model.GetUserByID(ctx, userID)
		if err != nil {
			return nil, err
		}

		return wa.NewWebAuthnUser(ctx, user, parsedResponse.Response.AuthenticatorData.Flags), nil
	}, *sessionData, parsedResponse)
	if user != nil {
		op.SetWebAttrs(attribute.Int64("user_id", user.ID))
	}
	if err != nil {
		// Failed authentication attempt.
		op.Outcome("refused_assertion_invalid")
		log.Info("Failed authentication attempt for passkey from %s: %v", ctx.RemoteAddr(), err)
		ctx.Status(http.StatusForbidden)
		return
	}
	op.SetWebAttrs(attribute.Bool("user_present", cred.Flags.UserPresent), attribute.Bool("user_verified", cred.Flags.UserVerified))

	if !cred.Flags.UserPresent {
		op.Outcome("refused_user_not_present")
		ctx.Status(http.StatusBadRequest)
		return
	}

	if user == nil {
		op.Outcome("refused_unknown_user")
		ctx.Status(http.StatusBadRequest)
		return
	}

	// Ensure that the credential wasn't cloned by checking if CloneWarning is set.
	// (This is set if the sign counter is less than the one we have stored.)
	if cred.Authenticator.CloneWarning {
		op.Outcome("refused_cloned_credential")
		log.Info("Failed authentication attempt for %s from %s: cloned credential", user.Name, ctx.RemoteAddr())
		ctx.Status(http.StatusForbidden)
		return
	}

	// Success! Get the credential and update the sign count with the new value we received.
	dbCred, err := auth.GetWebAuthnCredentialByCredID(ctx, user.ID, cred.ID)
	if err != nil {
		op.Fail(err)
		ctx.ServerError("GetWebAuthnCredentialByCredID", err)
		return
	}
	op.SetWebAttrs(attribute.Int64("sign_count_before", int64(dbCred.SignCount)), attribute.Int64("sign_count_after", int64(cred.Authenticator.SignCount)))

	dbCred.SignCount = cred.Authenticator.SignCount
	if err := dbCred.UpdateSignCount(ctx); err != nil {
		op.Fail(err)
		ctx.ServerError("UpdateSignCount", err)
		return
	}

	if err := completePendingLinks(ctx, user); err != nil {
		op.Fail(err)
		ctx.ServerError("completePendingLinks", err)
		return
	}

	remember := false // TODO: implement remember me
	handleSignInFull(ctx, user, remember)
	op.Outcome("signed_in")
	ctx.JSONRedirect(consumeAuthRedirectLink(ctx))
}

// WebAuthnLoginAssertion submits a WebAuthn challenge to the browser
func WebAuthnLoginAssertion(ctx *context.Context) {
	op := webop.StartWebOp(ctx, "auth_webauthn_challenge", attribute.String("webauthn_flow", "second_factor"), attribute.Bool("passkey_auth_enabled", setting.Service.EnablePasskeyAuth))
	defer op.End()
	// Ensure user is in a WebAuthn session.
	idSess, ok := ctx.Session.Get("twofaUid").(int64)
	if !ok || idSess == 0 {
		op.Outcome("refused_no_pending_sign_in")
		ctx.ServerError("UserSignIn", errors.New("not in WebAuthn session"))
		return
	}
	op.SetWebAttrs(attribute.Int64("user_id", idSess))

	user, err := user_model.GetUserByID(ctx, idSess)
	if err != nil {
		op.Fail(err)
		ctx.ServerError("UserSignIn", err)
		return
	}

	exists, err := auth.ExistsWebAuthnCredentialsForUID(ctx, user.ID)
	if err != nil {
		op.Fail(err)
		ctx.ServerError("UserSignIn", err)
		return
	}
	if !exists {
		op.Outcome("refused_no_device_registered")
		ctx.ServerError("UserSignIn", errors.New("no device registered"))
		return
	}

	webAuthnUser := wa.NewWebAuthnUser(ctx, user)
	// "discouraged" would hide credProtect protected credentials
	assertion, sessionData, err := wa.WebAuthn.BeginLogin(webAuthnUser, webauthn.WithUserVerification(protocol.VerificationPreferred))
	if err != nil {
		op.Fail(err)
		ctx.ServerError("webauthn.BeginLogin", err)
		return
	}

	if err := ctx.Session.Set("webauthnAssertion", sessionData); err != nil {
		op.Fail(err)
		ctx.ServerError("Session.Set", err)
		return
	}
	op.Outcome("issued")
	ctx.JSON(http.StatusOK, assertion)
}

// WebAuthnLoginAssertionPost validates the signature and logs the user in
func WebAuthnLoginAssertionPost(ctx *context.Context) {
	op := webop.StartWebOp(ctx, "auth_webauthn_signin")
	defer func() {
		op.SetWebAttrs(attribute.Int64("session_user_id_after", sessionUserID(ctx)))
		op.End()
	}()
	idSess, ok := ctx.Session.Get("twofaUid").(int64)
	sessionData, okData := ctx.Session.Get("webauthnAssertion").(*webauthn.SessionData)
	if !ok || !okData || sessionData == nil || idSess == 0 {
		op.Outcome("refused_no_challenge")
		ctx.ServerError("UserSignIn", errors.New("not in WebAuthn session"))
		return
	}
	op.SetWebAttrs(attribute.Int64("user_id", idSess))
	defer func() {
		_ = ctx.Session.Delete("webauthnAssertion")
	}()

	// Load the user from the db
	user, err := user_model.GetUserByID(ctx, idSess)
	if err != nil {
		op.Fail(err)
		ctx.ServerError("UserSignIn", err)
		return
	}

	log.Trace("Finishing webauthn authentication with user: %s", user.Name)

	// Now we do the equivalent of webauthn.FinishLogin using a combination of our session data
	// (from webauthnAssertion) and verify the provided request.0
	parsedResponse, err := protocol.ParseCredentialRequestResponse(ctx.Req)
	if err != nil {
		// Failed authentication attempt.
		op.Outcome("refused_invalid_response")
		log.Info("Failed authentication attempt for %s from %s: %v", user.Name, ctx.RemoteAddr(), err)
		ctx.Status(http.StatusForbidden)
		return
	}

	// Validate the parsed response.
	webAuthnUser := wa.NewWebAuthnUser(ctx, user, parsedResponse.Response.AuthenticatorData.Flags)
	cred, err := wa.WebAuthn.ValidateLogin(webAuthnUser, *sessionData, parsedResponse)
	if err != nil {
		// Failed authentication attempt.
		op.Outcome("refused_assertion_invalid")
		log.Info("Failed authentication attempt for %s from %s: %v", user.Name, ctx.RemoteAddr(), err)
		ctx.Status(http.StatusForbidden)
		return
	}
	op.SetWebAttrs(attribute.Bool("user_present", cred.Flags.UserPresent), attribute.Bool("user_verified", cred.Flags.UserVerified))

	// Ensure that the credential wasn't cloned by checking if CloneWarning is set.
	// (This is set if the sign counter is less than the one we have stored.)
	if cred.Authenticator.CloneWarning {
		op.Outcome("refused_cloned_credential")
		log.Info("Failed authentication attempt for %s from %s: cloned credential", user.Name, ctx.RemoteAddr())
		ctx.Status(http.StatusForbidden)
		return
	}

	// Success! Get the credential and update the sign count with the new value we received.
	dbCred, err := auth.GetWebAuthnCredentialByCredID(ctx, user.ID, cred.ID)
	if err != nil {
		op.Fail(err)
		ctx.ServerError("GetWebAuthnCredentialByCredID", err)
		return
	}
	op.SetWebAttrs(attribute.Int64("sign_count_before", int64(dbCred.SignCount)), attribute.Int64("sign_count_after", int64(cred.Authenticator.SignCount)))

	dbCred.SignCount = cred.Authenticator.SignCount
	if err := dbCred.UpdateSignCount(ctx); err != nil {
		op.Fail(err)
		ctx.ServerError("UpdateSignCount", err)
		return
	}

	if err := completePendingLinks(ctx, user); err != nil {
		op.Fail(err)
		ctx.ServerError("completePendingLinks", err)
		return
	}

	remember := ctx.Session.Get("twofaRemember").(bool) //nolint:forcetypeassert // must exist
	handleSignInFull(ctx, user, remember)
	_ = ctx.Session.Delete("twofaUid")
	op.Outcome("signed_in")
	ctx.JSONRedirect(consumeAuthRedirectLink(ctx))
}
