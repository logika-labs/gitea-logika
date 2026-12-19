// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package auth

import (
	"encoding/gob"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"gitea.dev/models/auth"
	user_model "gitea.dev/models/user"
	auth_module "gitea.dev/modules/auth"
	"gitea.dev/modules/container"
	"gitea.dev/modules/egress"
	"gitea.dev/modules/httplib"
	"gitea.dev/modules/log"
	"gitea.dev/modules/optional"
	"gitea.dev/modules/session"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/util"
	"gitea.dev/routers/web/webop"
	"gitea.dev/services/audit"
	source_service "gitea.dev/services/auth/source"
	"gitea.dev/services/auth/source/oauth2"
	"gitea.dev/services/context"
	"gitea.dev/services/externalaccount"
	user_service "gitea.dev/services/user"

	"github.com/markbates/goth"
	"github.com/markbates/goth/gothic"
	"go.opentelemetry.io/otel/attribute"
	go_oauth2 "golang.org/x/oauth2"
)

// SignInOAuth handles the OAuth2 login buttons
func SignInOAuth(ctx *context.Context) {
	op := webop.StartWebOp(ctx, "auth_oauth2_start")
	defer op.End()
	authName := ctx.PathParam("provider")
	authSource, err := auth.GetActiveOAuth2SourceByAuthName(ctx, authName)
	if err != nil {
		if errors.Is(err, util.ErrNotExist) {
			op.Outcome("refused_unknown_provider")
		} else {
			op.Fail(err)
		}
		ctx.ServerError("SignIn", err)
		return
	}
	op.SetWebAttrs(attribute.Int64("auth_source_id", authSource.ID), attribute.Bool("auth_source_active", authSource.IsActive),
		attribute.Int64("auth_source_type", int64(authSource.Type)))

	rememberAuthRedirectLink(ctx)

	// try to do a direct callback flow, so we don't authenticate the user again but use the valid accesstoken to get the user
	user, gothUser, err := oAuth2UserLoginCallback(ctx, authSource, ctx.Req, ctx.Resp)
	if err == nil && user != nil {
		// we got the user without going through the whole OAuth2 authentication flow again
		op.SetWebAttrs(attribute.Int64("user_id", user.ID),
			attribute.Int64("external_login_user_id_before", externalLoginUserID(ctx, op, authSource.ID, gothUser.UserID)),
			attribute.Bool("user_login_source_matches", user.LoginSource == authSource.ID && user.LoginName == gothUser.UserID))
		op.Outcome("signed_in_directly")
		handleOAuth2SignIn(ctx, authSource, user, gothUser)
		return
	}

	oauth2Source := auth.MustSourceCfg[*oauth2.Source](authSource)

	if err = oauth2Source.Callout(ctx.Req, ctx.Resp); err != nil {
		if strings.Contains(err.Error(), "no provider for ") {
			if err = oauth2.ResetOAuth2(ctx); err != nil {
				op.Fail(err)
				ctx.ServerError("SignIn", err)
				return
			}
			if err = oauth2Source.Callout(ctx.Req, ctx.Resp); err != nil {
				op.Fail(err)
				ctx.ServerError("SignIn", err)
				return
			}
			op.Outcome("redirected_to_provider")
			return
		}
		op.Fail(err)
		ctx.ServerError("SignIn", err)
		return
	}
	op.Outcome("redirected_to_provider")
	// redirect is done in oauth2.Auth
}

// SignInOAuthCallback handles the callback from the given provider
func SignInOAuthCallback(ctx *context.Context) {
	op := webop.StartWebOp(ctx, "auth_oauth2_callback",
		attribute.Bool("provider_error_given", ctx.Req.FormValue("error") != ""),
		attribute.Bool("auto_registration_enabled", setting.OAuth2Client.EnableAutoRegistration),
		attribute.Bool("internal_registration_only", setting.Service.AllowOnlyInternalRegistration),
		attribute.String("account_linking_mode", string(setting.OAuth2Client.AccountLinking)),
		attribute.Int64("session_user_id_before", sessionUserID(ctx)),
	)
	var linkSourceID int64
	var externalID string
	defer func() {
		twofaUID, _ := ctx.Session.Get("twofaUid").(int64)
		op.SetWebAttrs(attribute.Int64("session_user_id_after", sessionUserID(ctx)), attribute.Int64("twofa_user_id_after", twofaUID))
		if externalID != "" {
			op.SetWebAttrs(attribute.Int64("external_login_user_id_after", externalLoginUserID(ctx, op, linkSourceID, externalID)))
		}
		op.End()
	}()
	if ctx.Doer != nil {
		op.SetWebAttrs(attribute.Int64("actor_id", ctx.Doer.ID))
	}
	if ctx.Req.FormValue("error") != "" {
		var errorKeyValues []string
		for k, vv := range ctx.Req.Form {
			for _, v := range vv {
				errorKeyValues = append(errorKeyValues, fmt.Sprintf("%s = %s", html.EscapeString(k), html.EscapeString(v)))
			}
		}
		sort.Strings(errorKeyValues)
		ctx.Flash.Error(strings.Join(errorKeyValues, "\n"), true)
	}

	// first look if the provider is still active
	authName := ctx.PathParam("provider")
	authSource, err := auth.GetActiveOAuth2SourceByAuthName(ctx, authName)
	if err != nil {
		if errors.Is(err, util.ErrNotExist) {
			op.Outcome("refused_unknown_provider")
		} else {
			op.Fail(err)
		}
		ctx.ServerError("SignIn", err)
		return
	}

	if authSource == nil {
		op.Fail(errors.New("no valid provider found"))
		ctx.ServerError("SignIn", errors.New("no valid provider found, check configured callback url in provider"))
		return
	}
	op.SetWebAttrs(attribute.Int64("auth_source_id", authSource.ID))

	u, gothUser, err := oAuth2UserLoginCallback(ctx, authSource, ctx.Req, ctx.Resp)
	if err != nil {
		if uplerr, ok := err.(user_model.ErrUserProhibitLogin); ok {
			op.Outcome("refused_login_prohibited")
			op.SetWebAttrs(attribute.Bool("required_claim_configured", auth.MustSourceCfg[*oauth2.Source](authSource).RequiredClaimName != ""))
			log.Info("Failed authentication attempt for %s from %s: %v", uplerr.Name, ctx.RemoteAddr(), err)
			ctx.Data["Title"] = ctx.Tr("auth.prohibit_login")
			ctx.HTML(http.StatusOK, "user/auth/prohibit_login")
			return
		}
		if callbackErr, ok := err.(errCallback); ok {
			if callbackErr.Code == "internal" {
				op.Error(err) // the provider exchange failed on our side or theirs, not the user's choice
			}
			op.Outcome("refused_provider_error")
			op.SetWebAttrs(attribute.String("provider_error_code", callbackErr.Code))
			log.Info("Failed OAuth callback: (%v) %v", callbackErr.Code, callbackErr.Description)
			switch callbackErr.Code {
			case "access_denied":
				ctx.Flash.Error(ctx.Tr("auth.oauth.signin.error.access_denied"))
			case "temporarily_unavailable":
				ctx.Flash.Error(ctx.Tr("auth.oauth.signin.error.temporarily_unavailable"))
			default:
				ctx.Flash.Error(ctx.Tr("auth.oauth.signin.error.general", callbackErr.Description))
			}
			ctx.Redirect(setting.AppSubURL + "/user/login")
			return
		}
		if err, ok := err.(*go_oauth2.RetrieveError); ok {
			op.Error(err)
			op.Outcome("refused_provider_error")
			op.SetWebAttrs(attribute.String("provider_error_code", err.ErrorCode))
			ctx.Flash.Error("OAuth2 RetrieveError: " + err.Error())
			ctx.Redirect(setting.AppSubURL + "/user/login")
			return
		}
		op.Fail(err)
		ctx.ServerError("UserSignIn", err)
		return
	}
	linkSourceID, externalID = authSource.ID, gothUser.UserID
	op.SetWebAttrs(attribute.Bool("user_found", u != nil))
	if externalID != "" {
		op.SetWebAttrs(attribute.Int64("external_login_user_id_before", externalLoginUserID(ctx, op, authSource.ID, externalID)))
	}
	if u != nil {
		op.SetWebAttrs(attribute.Int64("user_id", u.ID),
			attribute.Bool("user_login_source_matches", u.LoginSource == authSource.ID && u.LoginName == gothUser.UserID))
	}

	if u == nil {
		if ctx.Doer != nil {
			// attach user to the current signed-in user
			err = externalaccount.LinkAccountToUser(ctx, authSource.ID, ctx.Doer, gothUser)
			if err != nil {
				op.Fail(err)
				ctx.ServerError("UserLinkAccount", err)
				return
			}

			op.Outcome("linked_to_signed_in_user")
			ctx.Redirect(setting.AppSubURL + "/user/settings/security")
			return
		} else if !setting.Service.AllowOnlyInternalRegistration && setting.OAuth2Client.EnableAutoRegistration {
			// create new user with details from oauth2 provider
			var missingFields []string
			if gothUser.UserID == "" {
				missingFields = append(missingFields, "sub")
			}
			if gothUser.Email == "" {
				missingFields = append(missingFields, "email")
			}
			uname, err := extractUserNameFromOAuth2(&gothUser)
			if err != nil {
				op.Fail(err)
				ctx.ServerError("UserSignIn", err)
				return
			}
			if uname == "" {
				switch setting.OAuth2Client.Username {
				case setting.OAuth2UsernameNickname:
					missingFields = append(missingFields, "nickname")
				case setting.OAuth2UsernamePreferredUsername:
					missingFields = append(missingFields, "preferred_username")
				} // else: "UserID" and "Email" have been handled above separately
			}
			if len(missingFields) > 0 {
				log.Error(`OAuth2 auto registration (ENABLE_AUTO_REGISTRATION) is enabled but OAuth2 provider %q doesn't return required fields: %s. `+
					`Suggest to: disable auto registration, or make OPENID_CONNECT_SCOPES (for OpenIDConnect) / Authentication Source Scopes (for Admin panel) to request all required fields, and the fields shouldn't be empty.`,
					authSource.Name, strings.Join(missingFields, ","))
				// The RawData is the only way to pass the missing fields to the another page at the moment, other ways all have various problems:
				// by session or cookie: difficult to clean or reset; by URL: could be injected with uncontrollable content; by ctx.Flash: the link_account page is a mess ...
				// Since the RawData is for the provider's data, so we need to use our own prefix here to avoid conflict.
				if gothUser.RawData == nil {
					gothUser.RawData = make(map[string]any)
				}
				gothUser.RawData["__giteaAutoRegMissingFields"] = missingFields
				op.Outcome("link_required_missing_fields")
				op.SetWebAttrs(attribute.StringSlice("missing_claims", missingFields))
				showLinkingLogin(ctx, authSource.ID, gothUser)
				return
			}
			u = &user_model.User{
				Name:        uname,
				Email:       gothUser.Email,
				LoginType:   auth.OAuth2,
				LoginSource: authSource.ID,
				LoginName:   gothUser.UserID,
			}

			overwriteDefault := &user_model.CreateUserOverwriteOptions{
				IsActive: optional.Some(!setting.OAuth2Client.RegisterEmailConfirm && !setting.Service.RegisterManualConfirm),
			}

			source := auth.MustSourceCfg[*oauth2.Source](authSource)

			linkAccountData := &LinkAccountData{authSource.ID, gothUser}
			if setting.OAuth2Client.AccountLinking == setting.OAuth2AccountLinkingDisabled {
				linkAccountData = nil
			}
			if !createAndHandleCreatedUser(ctx, "", nil, u, overwriteDefault, linkAccountData) {
				// error already handled
				op.Outcome("auto_registration_stopped")
				return
			}
			op.SetWebAttrs(attribute.Int64("user_id", u.ID))

			if err := syncGroupsToTeams(ctx, source, &gothUser, u); err != nil {
				op.Fail(err)
				ctx.ServerError("SyncGroupsToTeams", err)
				return
			}
			op.Outcome("auto_registered")
		} else {
			// no existing user is found, request attach or new account
			op.Outcome("link_required")
			showLinkingLogin(ctx, authSource.ID, gothUser)
			return
		}
	}

	if u.ID != 0 && !op.HasOutcome() {
		op.Outcome("signing_in")
	}
	handleOAuth2SignIn(ctx, authSource, u, gothUser)
}

// externalLoginUserID reads back which account the external identity is linked to, 0 for none.
func externalLoginUserID(ctx *context.Context, op *webop.Op, sourceID int64, externalID string) int64 {
	ext, has, err := user_model.GetExternalLogin(ctx, sourceID, externalID)
	if err != nil {
		op.Error(err)
		return -1
	}
	if !has {
		return 0
	}
	return ext.UserID
}

func claimValueToStringSet(claimValue any) container.Set[string] {
	var groups []string

	switch rawGroup := claimValue.(type) {
	case []string:
		groups = rawGroup
	case []any:
		for _, group := range rawGroup {
			groups = append(groups, fmt.Sprintf("%s", group))
		}
	default:
		str := fmt.Sprintf("%s", rawGroup)
		groups = strings.Split(str, ",")
	}
	return container.SetOf(groups...)
}

func syncGroupsToTeams(ctx *context.Context, source *oauth2.Source, gothUser *goth.User, u *user_model.User) error {
	if source.GroupTeamMap != "" || source.GroupTeamMapRemoval {
		groupTeamMapping, err := auth_module.UnmarshalGroupTeamMapping(source.GroupTeamMap)
		if err != nil {
			return err
		}

		groups := getClaimedGroups(source, gothUser)

		if err := source_service.SyncGroupsToTeams(ctx, u, groups, groupTeamMapping, source.GroupTeamMapRemoval); err != nil {
			return err
		}
	}

	return nil
}

func getClaimedGroups(source *oauth2.Source, gothUser *goth.User) container.Set[string] {
	groupClaims, has := gothUser.RawData[source.GroupClaimName]
	if !has {
		return nil
	}

	return claimValueToStringSet(groupClaims)
}

func getUserAdminAndRestrictedFromGroupClaims(source *oauth2.Source, gothUser *goth.User) (isAdmin optional.Option[user_service.UpdateOptionField[bool]], isRestricted optional.Option[bool]) {
	groups := getClaimedGroups(source, gothUser)

	if source.AdminGroup != "" {
		isAdmin = user_service.UpdateOptionFieldFromSync(groups.Contains(source.AdminGroup))
	}
	if source.RestrictedGroup != "" {
		isRestricted = optional.Some(groups.Contains(source.RestrictedGroup))
	}

	return isAdmin, isRestricted
}

type LinkAccountData struct {
	AuthSourceID int64
	GothUser     goth.User
}

func init() {
	gob.Register(LinkAccountData{}) // TODO: CHI-SESSION-GOB-REGISTER
}

func oauth2GetLinkAccountData(ctx *context.Context) *LinkAccountData {
	v, ok := ctx.Session.Get("linkAccountData").(LinkAccountData)
	if !ok {
		return nil
	}
	return &v
}

func Oauth2SetLinkAccountData(ctx *context.Context, linkAccountData LinkAccountData) error {
	return ctx.Session.Set("linkAccountData", linkAccountData)
}

func showLinkingLogin(ctx *context.Context, authSourceID int64, gothUser goth.User) {
	if err := Oauth2SetLinkAccountData(ctx, LinkAccountData{authSourceID, gothUser}); err != nil {
		ctx.ServerError("Oauth2SetLinkAccountData", err)
		return
	}
	ctx.Redirect(setting.AppSubURL + "/user/link_account")
}

func oauth2AvatarHTTPClient() *http.Client {
	return &http.Client{
		Timeout:   30 * time.Second,
		Transport: egress.NewSecurityPolicy("oauth2-avatar").NewHTTPTransport(),
	}
}

// oauth2UpdateAvatarIfNeed returns how the avatar sync ended, for its caller's event.
func oauth2UpdateAvatarIfNeed(ctx *context.Context, avatarURL string, u *user_model.User) string {
	if !setting.OAuth2Client.UpdateAvatar || len(avatarURL) == 0 {
		return "skipped"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, avatarURL, nil)
	if err != nil {
		log.Warn("invalid avatar URL %q: %v", avatarURL, err)
		return "refused_invalid_url"
	}
	// Some hosts (e.g. Wikimedia) reject Go's default User-Agent.
	req.Header.Set("User-Agent", "Gitea "+setting.AppVer)

	resp, err := oauth2AvatarHTTPClient().Do(req)
	if err != nil {
		log.Warn("fetch %q failed: %v", avatarURL, err)
		return "failed_fetch"
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		log.Warn("fetch %q returned status %d", avatarURL, resp.StatusCode)
		return "failed_fetch_status"
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, setting.Avatar.MaxFileSize+1))
	if err != nil {
		log.Warn("read body from %q failed: %v", avatarURL, err)
		return "failed_fetch"
	}
	if int64(len(data)) > setting.Avatar.MaxFileSize {
		log.Warn("avatar from %q exceeds max size %d", avatarURL, setting.Avatar.MaxFileSize)
		return "refused_too_large"
	}
	if err := user_service.UploadAvatar(ctx, u, data); err != nil {
		log.Warn("UploadAvatar for user %q failed: %v", u.Name, err)
		return "failed_upload"
	}
	return "updated"
}

func handleOAuth2SignIn(ctx *context.Context, authSource *auth.Source, u *user_model.User, gothUser goth.User) {
	op := webop.StartWebOp(ctx, "auth_oauth2_signin",
		attribute.Int64("auth_source_id", authSource.ID),
		attribute.Int64("user_id", u.ID),
		attribute.Bool("source_skips_two_factor", authSource.TwoFactorShouldSkip()),
		attribute.Bool("user_is_admin_before", u.IsAdmin),
		attribute.Bool("user_is_active_before", u.IsActive),
	)
	defer func() {
		op.SetWebAttrs(
			attribute.Bool("user_is_admin_after", u.IsAdmin),
			attribute.Bool("user_is_active_after", u.IsActive),
			attribute.Int64("session_user_id_after", sessionUserID(ctx)),
		)
		op.End()
	}()
	oauth2SignInSync(ctx, op, authSource.ID, u, gothUser)
	if ctx.Written() {
		return
	}

	needs2FA := false
	if !authSource.TwoFactorShouldSkip() {
		var err error
		if needs2FA, err = auth.HasTwoFactorOrWebAuthn(ctx, u.ID); err != nil {
			op.Fail(err)
			ctx.ServerError("UserSignIn", err)
			return
		}
		op.SetWebAttrs(attribute.Bool("user_has_two_factor", needs2FA))
	}

	oauth2Source := auth.MustSourceCfg[*oauth2.Source](authSource)

	groupTeamMapping, err := auth_module.UnmarshalGroupTeamMapping(oauth2Source.GroupTeamMap)
	if err != nil {
		op.Fail(err)
		ctx.ServerError("UnmarshalGroupTeamMapping", err)
		return
	}

	groups := getClaimedGroups(oauth2Source, &gothUser)

	opts := &user_service.UpdateOptions{}

	// HINT: OAUTH-AUTO-SYNC-USER-ACTIVATION: see services/auth/source/oauth2/source_sync.go
	// Reactivate user only if they were disabled by the OAuth2 auto sync cron (invalid_grant),
	// which clears AccessToken/RefreshToken/ExpiresAt on the ExternalLoginUser row
	// An admin-disabled user has no such signature, so we leave IsActive alone
	// and let verifyAuthWithOptionsWeb route them through the prohibit-login / activate page.
	if !u.IsActive {
		extLogin, hasExt, err := user_model.GetExternalLogin(ctx, authSource.ID, gothUser.UserID)
		if err != nil {
			op.Fail(err)
			ctx.ServerError("GetExternalLogin", err)
			return
		}
		// the cron clears all three token fields when it disables a user, so require the
		// full signature; a RefreshToken alone is empty for many normal logins (e.g. GitHub
		// or OIDC without offline_access), which would otherwise reactivate admin-disabled users
		isDisabledByAutoSync := hasExt && extLogin.AccessToken == "" && extLogin.RefreshToken == "" && extLogin.ExpiresAt.IsZero()
		op.SetWebAttrs(attribute.Bool("external_login_tokens_cleared", isDisabledByAutoSync))
		if isDisabledByAutoSync {
			opts.IsActive = optional.Some(true)
		}
	}

	if oauth2Source.GroupTeamMap != "" || oauth2Source.GroupTeamMapRemoval {
		if err := source_service.SyncGroupsToTeams(ctx, u, groups, groupTeamMapping, oauth2Source.GroupTeamMapRemoval); err != nil {
			op.Fail(err)
			ctx.ServerError("SyncGroupsToTeams", err)
			return
		}
	}

	if err := externalaccount.EnsureLinkExternalToUser(ctx, authSource.ID, u, gothUser); err != nil {
		op.Fail(err)
		ctx.ServerError("EnsureLinkExternalToUser", err)
		return
	}

	// If this user is enrolled in 2FA and this source doesn't override it,
	// we can't sign the user in just yet. Instead, redirect them to the 2FA authentication page.
	if !needs2FA {
		// Register last login
		opts.SetLastLogin = true

		if err := user_service.UpdateUser(audit.WithDoer(ctx, user_model.NewAuthSourceUser()), u, opts); err != nil {
			op.Fail(err)
			ctx.ServerError("UpdateUser", err)
			return
		}
		userHasTwoFactorAuth, err := auth.HasTwoFactorOrWebAuthn(ctx, u.ID)
		if err != nil {
			op.Fail(err)
			ctx.ServerError("UpdateUser", err)
			return
		}

		if err := regenerateSession(ctx, map[string]any{
			session.KeyUID:                  u.ID,
			session.KeyUserHasTwoFactorAuth: userHasTwoFactorAuth,
			session.KeySignInMethod:         session.SignInMethodOAuth2,
		}); err != nil {
			op.Fail(err)
			ctx.ServerError("updateSession", err)
			return
		}

		if err := resetLocale(ctx, u); err != nil {
			op.Fail(err)
			ctx.ServerError("resetLocale", err)
			return
		}

		op.Outcome("signed_in")
		redirectAfterAuth(ctx)
		return
	}

	if opts.IsActive.Has() || opts.IsAdmin.Has() || opts.IsRestricted.Has() {
		if err := user_service.UpdateUser(audit.WithDoer(ctx, user_model.NewAuthSourceUser()), u, opts); err != nil {
			op.Fail(err)
			ctx.ServerError("UpdateUser", err)
			return
		}
	}

	handleTwoFactorRequired(ctx, u, false, map[string]any{session.KeySignInMethod: session.SignInMethodOAuth2})
	op.Outcome("two_factor_required")
}

// OAuth2UserLoginCallback attempts to handle the callback from the OAuth2 provider and if successful
// login the user
func oAuth2UserLoginCallback(ctx *context.Context, authSource *auth.Source, request *http.Request, response http.ResponseWriter) (*user_model.User, goth.User, error) {
	oauth2Source := auth.MustSourceCfg[*oauth2.Source](authSource)

	// Make sure that the response is not an error response.
	errorName := request.FormValue("error")

	if len(errorName) > 0 {
		errorDescription := request.FormValue("error_description")

		// Delete the goth session
		err := gothic.Logout(response, request)
		if err != nil {
			return nil, goth.User{}, err
		}

		return nil, goth.User{}, errCallback{
			Code:        errorName,
			Description: errorDescription,
		}
	}

	// Proceed to authenticate through goth.
	gothUser, err := oauth2Source.Callback(request, response)
	if err != nil {
		if err.Error() == "securecookie: the value is too long" || strings.Contains(err.Error(), "Data too long") {
			err = fmt.Errorf("OAuth2 Provider %s returned too long a token. Current max: %d. Either increase the [OAuth2] MAX_TOKEN_LENGTH or reduce the information returned from the OAuth2 provider", authSource.Name, setting.OAuth2.MaxTokenLength)
			log.Error("oauth2Source.Callback failed: %v", err)
		} else {
			err = errCallback{Code: "internal", Description: err.Error()}
		}
		return nil, goth.User{}, err
	}

	if oauth2Source.RequiredClaimName != "" {
		claimInterface, has := gothUser.RawData[oauth2Source.RequiredClaimName]
		if !has {
			return nil, goth.User{}, user_model.ErrUserProhibitLogin{Name: gothUser.UserID}
		}

		if oauth2Source.RequiredClaimValue != "" {
			groups := claimValueToStringSet(claimInterface)

			if !groups.Contains(oauth2Source.RequiredClaimValue) {
				return nil, goth.User{}, user_model.ErrUserProhibitLogin{Name: gothUser.UserID}
			}
		}
	}

	user, hasUser, err := user_model.GetIndividualUserByLoginSource(ctx, auth.OAuth2, authSource.ID, gothUser.UserID)
	if err != nil {
		return nil, goth.User{}, err
	}

	if hasUser {
		return user, gothUser, nil
	}

	// search in external linked users
	externalLoginUser, hasUser, err := user_model.GetExternalLogin(ctx, authSource.ID, gothUser.UserID)
	if err != nil {
		return nil, goth.User{}, err
	}
	if hasUser {
		user, err = user_model.GetUserByID(ctx, externalLoginUser.UserID)
		if err != nil && !user_model.IsErrUserNotExist(err) {
			return nil, goth.User{}, err
		}
		if err == nil && user.IsIndividual() {
			return user, gothUser, nil
		}

		// The external login record is stale: the linked user no longer exists, or it exists but is
		// not an individual user (only individual users can sign in, so a link pointing at an
		// organization, bot or remote user can never resolve). Remove it so the next sign-in can
		// relink the external account to the correct user. Nothing is lost, because the link is
		// recreated automatically on the next sign-in.
		reason := "linked user does not exist"
		if err == nil {
			reason = fmt.Sprintf("linked user type is %d", user.Type)
		}
		log.Warn("Ignoring stale external login link [external-id=%s login-source-id=%d user-id=%d]: %s", externalLoginUser.ExternalID, externalLoginUser.LoginSourceID, externalLoginUser.UserID, reason)

		if err := user_model.RemoveExternalLoginByExternalID(ctx, externalLoginUser.LoginSourceID, externalLoginUser.ExternalID); err != nil {
			return nil, goth.User{}, err
		}
	}

	// no user found to login
	return nil, gothUser, nil
}

// buildOIDCEndSessionURL constructs an OIDC RP-Initiated Logout URL for the
// given user. Returns "" if the user's auth source is not OIDC or doesn't
// advertise an end_session_endpoint.
func buildOIDCEndSessionURL(ctx *context.Context, doer *user_model.User) string {
	authSource, err := auth.GetSourceByID(ctx, doer.LoginSource)
	if err != nil {
		log.Error("Failed to get auth source for OIDC logout (source=%d): %v", doer.LoginSource, err)
		return ""
	}

	oauth2Cfg, ok := authSource.Cfg.(*oauth2.Source)
	if !ok {
		return ""
	}

	endSessionEndpoint := oauth2.GetOIDCEndSessionEndpoint(authSource.Name)
	if endSessionEndpoint == "" {
		return ""
	}

	endSessionURL, err := url.Parse(endSessionEndpoint)
	if err != nil {
		log.Error("Failed to parse end_session_endpoint %q: %v", endSessionEndpoint, err)
		return ""
	}

	// RP-Initiated Logout 1.0: use client_id to identify the client to the IdP.
	// https://openid.net/specs/openid-connect-rpinitiated-1_0.html#RPLogout
	params := endSessionURL.Query()
	params.Set("client_id", oauth2Cfg.ClientID)

	// AWS Cognito uses "logout_uri" instead of the standard "post_logout_redirect_uri"
	redirectURI := httplib.GuessCurrentAppURL(ctx)
	if oauth2Cfg.Provider == oauth2.ProviderNameAwsCognito {
		params.Set("logout_uri", redirectURI)
	} else {
		params.Set("post_logout_redirect_uri", redirectURI)
	}

	endSessionURL.RawQuery = params.Encode()
	return endSessionURL.String()
}
