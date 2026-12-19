// Copyright 2018 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package security

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	audit_model "gitea.dev/models/audit"
	"gitea.dev/models/auth"
	user_model "gitea.dev/models/user"
	wa "gitea.dev/modules/auth/webauthn"
	"gitea.dev/modules/log"
	"gitea.dev/modules/session"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/web"
	"gitea.dev/routers/web/webop"
	"gitea.dev/services/audit"
	"gitea.dev/services/context"
	"gitea.dev/services/forms"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"

	"go.opentelemetry.io/otel/attribute"
)

// WebAuthnRegister initializes the webauthn registration procedure
func WebAuthnRegister(ctx *context.Context) {
	op := webop.StartWebOp(ctx, "web_settings_webauthn", attribute.String("webauthn_action", "register_begin"), attribute.Int64("actor_id", ctx.Doer.ID), attribute.Bool("mfa_management_disabled", user_model.IsFeatureDisabledWithLoginType(ctx.Doer, setting.UserFeatureManageMFA)))
	defer op.End()
	if user_model.IsFeatureDisabledWithLoginType(ctx.Doer, setting.UserFeatureManageMFA) {
		op.Outcome("refused_feature_disabled")
		ctx.HTTPError(http.StatusNotFound)
		return
	}

	form := web.GetForm[*forms.WebauthnRegistrationForm](ctx)
	if form.Name == "" {
		// Set name to the hexadecimal of the current time
		form.Name = strconv.FormatInt(time.Now().UnixNano(), 16)
	}

	cred, err := auth.GetWebAuthnCredentialByName(ctx, ctx.Doer.ID, form.Name)
	if err != nil && !auth.IsErrWebAuthnCredentialNotExist(err) {
		op.Fail(err)
		ctx.ServerError("GetWebAuthnCredentialsByUID", err)
		return
	}
	if cred != nil {
		op.Outcome("refused_name_taken")
		ctx.HTTPError(http.StatusConflict, "Name already taken")
		return
	}

	_ = ctx.Session.Delete("webauthnRegistration")
	if err := ctx.Session.Set("webauthnName", form.Name); err != nil {
		op.Fail(err)
		ctx.ServerError("Unable to set session key for webauthnName", err)
		return
	}

	webAuthnUser := wa.NewWebAuthnUser(ctx, ctx.Doer)
	// the exclusions stop enrolling the same authenticator twice
	credentials, err := auth.GetWebAuthnCredentialsByUID(ctx, ctx.Doer.ID)
	if err != nil {
		op.Fail(err)
		ctx.ServerError("GetWebAuthnCredentialsByUID", err)
		return
	}
	op.SetWebAttrs(attribute.Int64("credentials_before", int64(len(credentials))))
	exclusions := webauthn.Credentials(credentials.ToCredentials()).CredentialDescriptors()
	credentialOptions, sessionData, err := wa.WebAuthn.BeginRegistration(webAuthnUser, webauthn.WithExclusions(exclusions), webauthn.WithAuthenticatorSelection(protocol.AuthenticatorSelection{
		ResidentKey: protocol.ResidentKeyRequirementRequired,
		// anything else makes Chromium raise it to credProtect level 3, hiding it from the second factor
		UserVerification: protocol.VerificationRequired,
	}))
	if err != nil {
		op.Fail(err)
		ctx.ServerError("Unable to BeginRegistration", err)
		return
	}

	// Save the session data as marshaled JSON
	if err = ctx.Session.Set("webauthnRegistration", sessionData); err != nil {
		op.Fail(err)
		ctx.ServerError("Unable to set session", err)
		return
	}

	op.Outcome("done")
	ctx.JSON(http.StatusOK, credentialOptions)
}

// WebauthnRegisterPost receives the response of the security key
func WebauthnRegisterPost(ctx *context.Context) {
	op := webop.StartWebOp(ctx, "web_settings_webauthn", attribute.String("webauthn_action", "register_finish"), attribute.Int64("actor_id", ctx.Doer.ID), attribute.Bool("mfa_management_disabled", user_model.IsFeatureDisabledWithLoginType(ctx.Doer, setting.UserFeatureManageMFA)))
	defer op.End()
	if user_model.IsFeatureDisabledWithLoginType(ctx.Doer, setting.UserFeatureManageMFA) {
		op.Outcome("refused_feature_disabled")
		ctx.HTTPError(http.StatusNotFound)
		return
	}

	name, ok := ctx.Session.Get("webauthnName").(string)
	if !ok || name == "" {
		op.Outcome("refused_no_pending_registration")
		ctx.ServerError("Get webauthnName", errors.New("no webauthnName"))
		return
	}

	// Load the session data
	sessionData, ok := ctx.Session.Get("webauthnRegistration").(*webauthn.SessionData)
	if !ok || sessionData == nil {
		op.Outcome("refused_no_pending_registration")
		ctx.ServerError("Get registration", errors.New("no registration"))
		return
	}
	defer func() {
		_ = ctx.Session.Delete("webauthnRegistration")
	}()

	// Verify that the challenge succeeded
	webAuthnUser := wa.NewWebAuthnUser(ctx, ctx.Doer)
	cred, err := wa.WebAuthn.FinishRegistration(webAuthnUser, *sessionData, ctx.Req)
	if err != nil {
		if pErr, ok := err.(*protocol.Error); ok {
			log.Error("Unable to finish registration due to error: %v\nDevInfo: %s", pErr, pErr.DevInfo)
		}
		op.Outcome("refused_attestation_invalid")
		ctx.ServerError("CreateCredential", err)
		return
	}

	dbCred, err := auth.GetWebAuthnCredentialByName(ctx, ctx.Doer.ID, name)
	if err != nil && !auth.IsErrWebAuthnCredentialNotExist(err) {
		op.Fail(err)
		ctx.ServerError("GetWebAuthnCredentialsByUID", err)
		return
	}
	if dbCred != nil {
		op.Outcome("refused_name_taken")
		ctx.HTTPError(http.StatusConflict, "Name already taken")
		return
	}

	// Create the credential
	dbCred, err = auth.CreateCredential(ctx, ctx.Doer.ID, name, cred)
	if err != nil {
		op.Fail(err)
		ctx.ServerError("CreateCredential", err)
		return
	}
	op.SetWebAttrs(attribute.Int64("webauthn_credential_id", dbCred.ID), attribute.Int64("webauthn_credential_user_id", dbCred.UserID))
	op.Outcome("done")
	_ = ctx.Session.Delete("webauthnName")
	_ = ctx.Session.Set(session.KeyUserHasTwoFactorAuth, true)

	audit.Record(ctx, audit_model.UserWebAuthAdd, ctx.Doer, "credential", dbCred.Name)

	ctx.JSON(http.StatusCreated, cred)
}

// WebauthnDelete deletes an security key by id
func WebauthnDelete(ctx *context.Context) {
	op := webop.StartWebOp(ctx, "web_settings_webauthn", attribute.String("webauthn_action", "delete"), attribute.Int64("actor_id", ctx.Doer.ID), attribute.Bool("mfa_management_disabled", user_model.IsFeatureDisabledWithLoginType(ctx.Doer, setting.UserFeatureManageMFA)))
	defer op.End()
	if user_model.IsFeatureDisabledWithLoginType(ctx.Doer, setting.UserFeatureManageMFA) {
		op.Outcome("refused_feature_disabled")
		ctx.HTTPError(http.StatusNotFound)
		return
	}

	cred, err := auth.GetWebAuthnCredentialByID(ctx, ctx.FormInt64("id"))
	if err != nil {
		if auth.IsErrWebAuthnCredentialNotExist(err) {
			op.Outcome("refused_not_found")
		} else {
			op.Fail(err)
		}
		ctx.NotFoundOrServerError("GetWebAuthnCredentialByID", auth.IsErrWebAuthnCredentialNotExist, err)
		return
	}
	op.SetWebAttrs(attribute.Int64("webauthn_credential_id", cred.ID), attribute.Int64("webauthn_credential_user_id", cred.UserID))

	if ok, err := auth.DeleteCredential(ctx, cred.ID, ctx.Doer.ID); err != nil {
		op.Fail(err)
		ctx.ServerError("DeleteCredential", err)
		return
	} else if ok {
		op.Outcome("done")
		audit.Record(ctx, audit_model.UserWebAuthRemove, ctx.Doer, "credential", cred.Name)
	} else {
		op.Outcome("skipped_not_owned")
	}
	ctx.JSONRedirect(setting.AppSubURL + "/user/settings/security")
}
