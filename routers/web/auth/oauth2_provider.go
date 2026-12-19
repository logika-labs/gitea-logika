// Copyright 2024 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package auth

import (
	"errors"
	"fmt"
	"html"
	"html/template"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	audit_model "gitea.dev/models/audit"
	"gitea.dev/models/auth"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/auth/httpauth"
	"gitea.dev/modules/json"
	"gitea.dev/modules/log"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/templates"
	"gitea.dev/modules/util"
	"gitea.dev/modules/web"
	"gitea.dev/routers/web/webop"
	"gitea.dev/services/audit"
	auth_service "gitea.dev/services/auth"
	"gitea.dev/services/context"
	"gitea.dev/services/forms"
	"gitea.dev/services/oauth2_provider"

	jwt "github.com/golang-jwt/jwt/v5"
	"go.opentelemetry.io/otel/attribute"
)

const (
	tplGrantAccess templates.TplName = "user/auth/grant"
	tplGrantError  templates.TplName = "user/auth/grant_error"
)

// TODO move error and responses to SDK or models

// AuthorizeErrorCode represents an error code specified in RFC 6749
// https://datatracker.ietf.org/doc/html/rfc6749#section-4.2.2.1
type AuthorizeErrorCode string

const (
	// ErrorCodeInvalidRequest represents the according error in RFC 6749
	ErrorCodeInvalidRequest AuthorizeErrorCode = "invalid_request"
	// ErrorCodeUnauthorizedClient represents the according error in RFC 6749
	ErrorCodeUnauthorizedClient AuthorizeErrorCode = "unauthorized_client"
	// ErrorCodeAccessDenied represents the according error in RFC 6749
	ErrorCodeAccessDenied AuthorizeErrorCode = "access_denied"
	// ErrorCodeUnsupportedResponseType represents the according error in RFC 6749
	ErrorCodeUnsupportedResponseType AuthorizeErrorCode = "unsupported_response_type"
	// ErrorCodeInvalidScope represents the according error in RFC 6749
	ErrorCodeInvalidScope AuthorizeErrorCode = "invalid_scope"
	// ErrorCodeServerError represents the according error in RFC 6749
	ErrorCodeServerError AuthorizeErrorCode = "server_error"
	// ErrorCodeTemporaryUnavailable represents the according error in RFC 6749
	ErrorCodeTemporaryUnavailable AuthorizeErrorCode = "temporarily_unavailable"
)

// AuthorizeError represents an error type specified in RFC 6749
// https://datatracker.ietf.org/doc/html/rfc6749#section-4.2.2.1
type AuthorizeError struct {
	ErrorCode        AuthorizeErrorCode `json:"error" form:"error"`
	ErrorDescription string
	State            string
}

// Error returns the error message
func (err AuthorizeError) Error() string {
	return fmt.Sprintf("%s: %s", err.ErrorCode, err.ErrorDescription)
}

// errCallback represents a oauth2 callback error
type errCallback struct {
	Code        string
	Description string
}

func (err errCallback) Error() string {
	return err.Description
}

type userInfoResponse struct {
	Sub               string   `json:"sub"`
	Name              string   `json:"name"`
	PreferredUsername string   `json:"preferred_username"`
	Email             string   `json:"email"`
	Picture           string   `json:"picture"`
	Groups            []string `json:"groups"`
}

// InfoOAuth manages request for userinfo endpoint
func InfoOAuth(ctx *context.Context) {
	authedMethod, _ := ctx.Data["AuthedMethod"].(string)
	tokenScope, _ := ctx.Data["ApiTokenScope"].(auth.AccessTokenScope)
	op := webop.StartWebOp(ctx, "oauth2_userinfo",
		attribute.String("auth_method", authedMethod),
		attribute.String("token_scope", string(tokenScope)),
	)
	defer op.End()
	if ctx.Doer != nil {
		op.SetWebAttrs(attribute.Int64("actor_id", ctx.Doer.ID))
	}
	if ctx.Doer == nil || ctx.Data["AuthedMethod"] != (&auth_service.OAuth2{}).Name() {
		op.Outcome("refused_unauthenticated")
		ctx.Resp.Header().Set("WWW-Authenticate", `Bearer realm="Gitea OAuth2"`)
		ctx.PlainText(http.StatusUnauthorized, "no valid authorization")
		return
	}

	// enforce the same user scope the REST API requires before returning identity
	// claims; OIDC access tokens map to the "all" scope, so standard OIDC clients
	// are unaffected and only explicitly-restricted tokens are rejected
	if allowed, err := tokenScope.HasScope(auth.AccessTokenScopeReadUser); err != nil {
		op.Fail(err)
		ctx.ServerError("HasScope", err)
		return
	} else if !allowed {
		op.Outcome("refused_scope")
		ctx.Resp.Header().Set("WWW-Authenticate", `Bearer realm="Gitea OAuth2"`)
		ctx.PlainText(http.StatusForbidden, "token does not have required scope: read:user")
		return
	}

	response := &userInfoResponse{
		Sub:               strconv.FormatInt(ctx.Doer.ID, 10),
		Name:              ctx.Doer.DisplayName(),
		PreferredUsername: ctx.Doer.Name,
		Email:             ctx.Doer.Email,
		Picture:           ctx.Doer.AvatarLink(ctx),
	}

	onlyPublicGroups, _ := tokenScope.PublicOnly()
	groups, err := oauth2_provider.GetOAuthGroupsForUser(ctx, ctx.Doer, onlyPublicGroups)
	if err != nil {
		op.Fail(err)
		ctx.ServerError("Oauth groups for user", err)
		return
	}
	response.Groups = groups

	op.SetWebAttrs(attribute.Bool("public_groups_only", onlyPublicGroups), attribute.Int64("groups_listed", int64(len(groups))))
	op.Outcome("served")
	ctx.JSON(http.StatusOK, response)
}

// RFC 6749 section 2.3.1: client_secret_basic credentials are form-urlencoded
func parseClientSecretBasic(authHeader string) (clientID, clientSecret string, ok bool) {
	parsed, _ := httpauth.ParseAuthorizationHeader(authHeader)
	if parsed.BasicAuth == nil {
		return "", "", false
	}
	clientID, errID := url.QueryUnescape(parsed.BasicAuth.Username)
	clientSecret, errSecret := url.QueryUnescape(parsed.BasicAuth.Password)
	return clientID, clientSecret, errID == nil && errSecret == nil
}

// IntrospectOAuth introspects an oauth token
func IntrospectOAuth(ctx *context.Context) {
	op := webop.StartWebOp(ctx, "oauth2_introspect")
	defer op.End()
	var introspectingApp *auth.OAuth2Application
	if clientID, clientSecret, ok := parseClientSecretBasic(ctx.Req.Header.Get("Authorization")); ok {
		app, err := auth.GetOAuth2ApplicationByClientID(ctx, clientID)
		if err != nil && !auth.IsErrOauthClientIDInvalid(err) {
			// this is likely a database error; log it and respond without details
			op.Fail(err)
			log.Error("Error retrieving client_id: %v", err)
			ctx.HTTPError(http.StatusInternalServerError)
			return
		}
		clientIDValid := err == nil && app.ValidateClientSecret([]byte(clientSecret))
		if clientIDValid {
			introspectingApp = app
		}
	}
	if introspectingApp == nil {
		// RFC 7662 requires the caller to authenticate to the introspection endpoint.
		// https://www.rfc-editor.org/rfc/rfc7662.html#section-2.1
		op.Outcome("refused_client_unauthenticated")
		ctx.Resp.Header().Set("WWW-Authenticate", `Basic realm="Gitea OAuth2"`)
		ctx.PlainText(http.StatusUnauthorized, "no valid authorization")
		return
	}
	op.SetWebAttrs(attribute.Int64("oauth2_app_id", introspectingApp.ID))

	var response struct {
		Active   bool   `json:"active"`
		Scope    string `json:"scope,omitempty"`
		Username string `json:"username,omitempty"`
		jwt.RegisteredClaims
	}

	form := web.GetForm[*forms.IntrospectTokenForm](ctx)
	token, err := oauth2_provider.ParseToken(form.Token, oauth2_provider.DefaultSigningKey)
	if err != nil {
		// RFC 7662 returns inactive token metadata for invalid/unknown tokens.
		// https://www.rfc-editor.org/rfc/rfc7662.html#section-2.2
		op.Outcome("inactive_invalid_token")
		log.Trace("Ignoring invalid token during introspection: %v", err)
		ctx.JSON(http.StatusOK, response)
		return
	}
	op.SetWebAttrs(attribute.Int64("grant_id", token.GrantID), attribute.Int64("token_counter", token.Counter), attribute.Int64("token_kind", int64(token.Kind)), attribute.Bool("invalidate_refresh_tokens", setting.OAuth2.InvalidateRefreshTokens))

	grant, err := auth.GetOAuth2GrantByID(ctx, token.GrantID)
	if err != nil {
		op.Fail(err)
		ctx.ServerError("GetOAuth2GrantByID", err)
		return
	}
	if grant != nil {
		op.SetWebAttrs(attribute.Int64("grant_app_id", grant.ApplicationID), attribute.Int64("grant_counter", grant.Counter))
	}
	if grant == nil || grant.ApplicationID != introspectingApp.ID || (token.Kind == oauth2_provider.KindRefreshToken && isRefreshTokenUsed(grant, token)) {
		// RFC 7662 allows the server to reply inactive when the caller must not learn more.
		// https://www.rfc-editor.org/rfc/rfc7662.html#section-2.2
		op.Outcome("inactive_grant_not_usable")
		ctx.JSON(http.StatusOK, response)
		return
	}

	if user, err := user_model.GetValidDoerUserByID(ctx, grant.UserID); err == nil {
		response.Active = true
		response.Scope = grant.Scope
		response.RegisteredClaims = oauth2_provider.NewJwtRegisteredClaimsFromUser(introspectingApp.ClientID, grant.UserID, nil /*exp*/)
		response.Username = user.Name
		op.SetWebAttrs(attribute.Int64("user_id", grant.UserID))
		op.Outcome("active")
	} else if !errors.Is(err, util.ErrNotExist) && !errors.Is(err, util.ErrPermissionDenied) {
		op.Fail(err)
		ctx.ServerError("GetValidDoerUserByID", err)
		return
	} else {
		op.Outcome("inactive_user_not_valid")
	}

	ctx.JSON(http.StatusOK, response)
}

func oauthDoerAuthorizePreCheck(ctx *context.Context, op *webop.Op, formState string) bool {
	if ctx.DoerNeedTwoFactorAuth() {
		op.Outcome("refused_two_factor_required")
		handleAuthorizeError(ctx, op, AuthorizeError{
			ErrorCode:        ErrorCodeAccessDenied,
			ErrorDescription: "two-factor authentication is required",
			State:            formState,
		}, "")
		return false
	}
	return true
}

// AuthorizeOAuth manages authorize requests
func AuthorizeOAuth(ctx *context.Context) {
	form := web.GetForm[*forms.AuthorizationForm](ctx)
	op := webop.StartWebOp(ctx, "oauth2_authorize",
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.String("response_type", form.ResponseType),
		attribute.String("code_challenge_method", form.CodeChallengeMethod),
	)
	defer op.End()
	if !oauthDoerAuthorizePreCheck(ctx, op, form.State) {
		return
	}

	app, err := auth.GetOAuth2ApplicationByClientID(ctx, form.ClientID)
	if err != nil {
		if auth.IsErrOauthClientIDInvalid(err) {
			op.Outcome("refused_unknown_client")
			handleAuthorizeError(ctx, op, AuthorizeError{
				ErrorCode:        ErrorCodeUnauthorizedClient,
				ErrorDescription: "Client ID not registered",
				State:            form.State,
			}, "")
			return
		}
		op.Fail(err)
		ctx.ServerError("GetOAuth2ApplicationByClientID", err)
		return
	}
	redirectURIRegistered := app.ContainsRedirectURI(form.RedirectURI)
	op.SetWebAttrs(
		attribute.Int64("oauth2_app_id", app.ID),
		attribute.Bool("app_is_confidential", app.ConfidentialClient),
		attribute.Bool("app_skips_secondary_authorization", app.SkipSecondaryAuthorization),
		attribute.Bool("redirect_uri_registered", redirectURIRegistered),
	)

	var user *user_model.User
	if app.UID != 0 {
		user, err = user_model.GetUserByID(ctx, app.UID)
		if err != nil {
			op.Fail(err)
			ctx.ServerError("GetUserByID", err)
			return
		}
	}

	if !redirectURIRegistered {
		op.Outcome("refused_unregistered_redirect_uri")
		handleAuthorizeError(ctx, op, AuthorizeError{
			ErrorCode:        ErrorCodeInvalidRequest,
			ErrorDescription: "Unregistered Redirect URI",
			State:            form.State,
		}, "")
		return
	}

	if form.ResponseType != "code" {
		op.Outcome("refused_unsupported_response_type")
		handleAuthorizeError(ctx, op, AuthorizeError{
			ErrorCode:        ErrorCodeUnsupportedResponseType,
			ErrorDescription: "Only code response type is supported.",
			State:            form.State,
		}, form.RedirectURI)
		return
	}

	// pkce support
	switch form.CodeChallengeMethod {
	case "S256", "plain":
		if err := ctx.Session.Set("CodeChallengeMethod", form.CodeChallengeMethod); err != nil {
			handleAuthorizeError(ctx, op, AuthorizeError{
				ErrorCode:        ErrorCodeServerError,
				ErrorDescription: "cannot set code challenge method",
				State:            form.State,
			}, form.RedirectURI)
			return
		}
		if err := ctx.Session.Set("CodeChallenge", form.CodeChallenge); err != nil {
			handleAuthorizeError(ctx, op, AuthorizeError{
				ErrorCode:        ErrorCodeServerError,
				ErrorDescription: "cannot set code challenge",
				State:            form.State,
			}, form.RedirectURI)
			return
		}
		// Here we're just going to try to release the session early
		if err := ctx.Session.Release(); err != nil {
			// we'll tolerate errors here as they *should* get saved elsewhere
			op.Error(err)
			log.Error("Unable to save changes to the session: %v", err)
		}
	case "":
		// "Authorization servers SHOULD reject authorization requests from native apps that don't use PKCE by returning an error message"
		// https://datatracker.ietf.org/doc/html/rfc8252#section-8.1
		if !app.ConfidentialClient {
			// "the authorization endpoint MUST return the authorization error response with the "error" value set to "invalid_request""
			// https://datatracker.ietf.org/doc/html/rfc7636#section-4.4.1
			op.Outcome("refused_pkce_required")
			handleAuthorizeError(ctx, op, AuthorizeError{
				ErrorCode:        ErrorCodeInvalidRequest,
				ErrorDescription: "PKCE is required for public clients",
				State:            form.State,
			}, form.RedirectURI)
			return
		}
	default:
		// "If the server supporting PKCE does not support the requested transformation, the authorization endpoint MUST return the authorization error response with "error" value set to "invalid_request"."
		// https://www.rfc-editor.org/rfc/rfc7636#section-4.4.1
		op.Outcome("refused_unsupported_challenge_method")
		handleAuthorizeError(ctx, op, AuthorizeError{
			ErrorCode:        ErrorCodeInvalidRequest,
			ErrorDescription: "unsupported code challenge method",
			State:            form.State,
		}, form.RedirectURI)
		return
	}

	grant, err := app.GetGrantByUserID(ctx, ctx.Doer.ID)
	if err != nil {
		handleServerError(ctx, op, form.State, form.RedirectURI)
		return
	}

	var addedScopes, removedScopes []string
	if grant != nil {
		if form.Scope == "" {
			form.Scope = grant.Scope
		}
		addedScopes, removedScopes = util.DiffSlice(strings.Fields(grant.Scope), strings.Fields(form.Scope))
	}
	scopeChanged := len(addedScopes) > 0 || len(removedScopes) > 0
	op.SetWebAttrs(attribute.Bool("grant_exists", grant != nil), attribute.Int64("scopes_added", int64(len(addedScopes))), attribute.Int64("scopes_removed", int64(len(removedScopes))))

	// Redirect if user already granted access and the application is confidential or trusted otherwise
	// I.e. always require authorization for untrusted public clients as recommended by RFC 6749 Section 10.2
	if (app.ConfidentialClient || app.SkipSecondaryAuthorization) && grant != nil && !scopeChanged {
		code, err := grant.GenerateNewAuthorizationCode(ctx, form.RedirectURI, form.CodeChallenge, form.CodeChallengeMethod)
		if err != nil {
			handleServerError(ctx, op, form.State, form.RedirectURI)
			return
		}
		redirect, err := code.GenerateRedirectURI(form.State)
		if err != nil {
			handleServerError(ctx, op, form.State, form.RedirectURI)
			return
		}
		// Update nonce to reflect the new session
		if len(form.Nonce) > 0 {
			err := grant.SetNonce(ctx, form.Nonce)
			if err != nil {
				op.Error(err)
				log.Error("Unable to update nonce: %v", err)
			}
		}
		op.Outcome("auto_approved")
		ctx.Redirect(redirect.String())
		return
	}

	// check if additional scopes
	ctx.Data["AdditionalScopes"] = oauth2_provider.GrantAdditionalScopes(form.Scope) != auth.AccessTokenScopeAll
	ctx.Data["AddedScopes"] = addedScopes

	// show authorize page to grant access
	ctx.Data["Application"] = app
	ctx.Data["RedirectURI"] = form.RedirectURI
	ctx.Data["State"] = form.State
	ctx.Data["Scope"] = form.Scope
	ctx.Data["Nonce"] = form.Nonce
	if user != nil {
		ctx.Data["ApplicationCreatorLinkHTML"] = template.HTML(fmt.Sprintf(`<a href="%s">@%s</a>`, html.EscapeString(user.HomeLink()), html.EscapeString(user.Name)))
	} else {
		ctx.Data["ApplicationCreatorLinkHTML"] = template.HTML(fmt.Sprintf(`<a href="%s">%s</a>`, html.EscapeString(setting.AppSubURL+"/"), html.EscapeString(setting.AppName)))
	}
	ctx.Data["ApplicationRedirectDomainHTML"] = template.HTML("<strong>" + html.EscapeString(form.RedirectURI) + "</strong>")
	// TODO document SESSION <=> FORM
	err = ctx.Session.Set("client_id", app.ClientID)
	if err != nil {
		handleServerError(ctx, op, form.State, form.RedirectURI)
		log.Error(err.Error())
		return
	}
	err = ctx.Session.Set("redirect_uri", form.RedirectURI)
	if err != nil {
		handleServerError(ctx, op, form.State, form.RedirectURI)
		log.Error(err.Error())
		return
	}
	err = ctx.Session.Set("state", form.State)
	if err != nil {
		handleServerError(ctx, op, form.State, form.RedirectURI)
		log.Error(err.Error())
		return
	}
	// Here we're just going to try to release the session early
	if err := ctx.Session.Release(); err != nil {
		// we'll tolerate errors here as they *should* get saved elsewhere
		op.Error(err)
		log.Error("Unable to save changes to the session: %v", err)
	}
	op.Outcome("consent_shown")
	ctx.HTML(http.StatusOK, tplGrantAccess)
}

// GrantApplicationOAuth manages the post request submitted when a user grants access to an application
func GrantApplicationOAuth(ctx *context.Context) {
	form := web.GetForm[*forms.GrantApplicationForm](ctx)
	sessionMatches := ctx.Session.Get("client_id") == form.ClientID && ctx.Session.Get("state") == form.State &&
		ctx.Session.Get("redirect_uri") == form.RedirectURI
	op := webop.StartWebOp(ctx, "oauth2_grant",
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.Bool("consent_given", form.Granted),
		attribute.Bool("authorize_session_matches", sessionMatches),
		attribute.String("requested_scope", form.Scope),
	)
	defer op.End()
	if !oauthDoerAuthorizePreCheck(ctx, op, form.State) {
		return
	}

	if !sessionMatches {
		op.Outcome("refused_session_mismatch")
		ctx.HTTPError(http.StatusBadRequest)
		return
	}

	if !form.Granted {
		op.Outcome("denied_by_user")
		handleAuthorizeError(ctx, op, AuthorizeError{
			State:            form.State,
			ErrorDescription: "the request is denied",
			ErrorCode:        ErrorCodeAccessDenied,
		}, form.RedirectURI)
		return
	}

	app, err := auth.GetOAuth2ApplicationByClientID(ctx, form.ClientID)
	if err != nil {
		op.Fail(err)
		ctx.ServerError("GetOAuth2ApplicationByClientID", err)
		return
	}
	op.SetWebAttrs(attribute.Int64("oauth2_app_id", app.ID))
	grant, err := app.GetGrantByUserID(ctx, ctx.Doer.ID)
	if err != nil {
		op.Fail(err)
		handleServerError(ctx, op, form.State, form.RedirectURI)
		return
	}
	op.SetWebAttrs(attribute.Bool("grant_exists", grant != nil))
	if grant != nil {
		op.SetWebAttrs(attribute.String("grant_scope_before", grant.Scope))
	}
	if grant == nil {
		grant, err = app.CreateGrant(ctx, ctx.Doer.ID, form.Scope)
		if err != nil {
			op.Fail(err)
			handleAuthorizeError(ctx, op, AuthorizeError{
				State:            form.State,
				ErrorDescription: "cannot create grant for user",
				ErrorCode:        ErrorCodeServerError,
			}, form.RedirectURI)
			return
		}

		audit.Record(ctx, audit_model.UserOAuth2ApplicationGrant, ctx.Doer, "oauth2_application", app.Name, "granted_scope", form.Scope)
	} else if grant.Scope != form.Scope {
		if err := auth.UpdateGrantScope(ctx, grant, form.Scope); err != nil {
			op.Fail(err)
			handleServerError(ctx, op, form.State, form.RedirectURI)
			return
		}
	}
	op.SetWebAttrs(attribute.Int64("grant_id", grant.ID), attribute.Int64("grant_user_id", grant.UserID), attribute.Int64("grant_app_id", grant.ApplicationID), attribute.String("grant_scope_after", grant.Scope))

	if len(form.Nonce) > 0 {
		err := grant.SetNonce(ctx, form.Nonce)
		if err != nil {
			op.Error(err)
			log.Error("Unable to update nonce: %v", err)
		}
	}

	var codeChallenge, codeChallengeMethod string
	codeChallenge, _ = ctx.Session.Get("CodeChallenge").(string)
	codeChallengeMethod, _ = ctx.Session.Get("CodeChallengeMethod").(string)

	code, err := grant.GenerateNewAuthorizationCode(ctx, form.RedirectURI, codeChallenge, codeChallengeMethod)
	if err != nil {
		handleServerError(ctx, op, form.State, form.RedirectURI)
		return
	}
	redirect, err := code.GenerateRedirectURI(form.State)
	if err != nil {
		handleServerError(ctx, op, form.State, form.RedirectURI)
		return
	}
	op.Outcome("granted")
	ctx.Redirect(redirect.String(), http.StatusSeeOther)
}

// OIDCKeys generates the JSON Web Key Set
func OIDCKeys(ctx *context.Context) {
	jwk, err := oauth2_provider.DefaultSigningKey.ToJWK()
	if err != nil {
		log.Error("Error converting signing key to JWK: %v", err)
		ctx.HTTPError(http.StatusInternalServerError)
		return
	}

	jwk["use"] = "sig"

	jwks := map[string][]map[string]string{
		"keys": {
			jwk,
		},
	}

	ctx.Resp.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(ctx.Resp)
	if err := enc.Encode(jwks); err != nil {
		log.Error("Failed to encode representation as json. Error: %v", err)
	}
}

// AccessTokenOAuth manages all access token requests by the client
func AccessTokenOAuth(ctx *context.Context) {
	form := *web.GetForm[*forms.AccessTokenForm](ctx)
	op := webop.StartWebOp(ctx, "oauth2_token",
		attribute.String("grant_type", form.GrantType),
		attribute.Bool("client_auth_header_given", ctx.Req.Header.Get("Authorization") != ""),
		attribute.Bool("invalidate_refresh_tokens", setting.OAuth2.InvalidateRefreshTokens),
	)
	defer op.End()
	// if there is no ClientID or ClientSecret in the request body, fill these fields by the Authorization header and ensure the provided field matches the Authorization header
	if form.ClientID == "" || form.ClientSecret == "" {
		if authHeader := ctx.Req.Header.Get("Authorization"); authHeader != "" {
			clientID, clientSecret, ok := parseClientSecretBasic(authHeader)
			if !ok {
				handleAccessTokenError(ctx, op, oauth2_provider.AccessTokenError{
					ErrorCode:        oauth2_provider.AccessTokenErrorCodeInvalidRequest,
					ErrorDescription: "cannot parse basic auth header",
				})
				return
			}
			// validate that any fields present in the form match the Basic auth header
			if form.ClientID != "" && form.ClientID != clientID {
				handleAccessTokenError(ctx, op, oauth2_provider.AccessTokenError{
					ErrorCode:        oauth2_provider.AccessTokenErrorCodeInvalidRequest,
					ErrorDescription: "client_id in request body inconsistent with Authorization header",
				})
				return
			}
			form.ClientID = clientID
			if form.ClientSecret != "" && form.ClientSecret != clientSecret {
				handleAccessTokenError(ctx, op, oauth2_provider.AccessTokenError{
					ErrorCode:        oauth2_provider.AccessTokenErrorCodeInvalidRequest,
					ErrorDescription: "client_secret in request body inconsistent with Authorization header",
				})
				return
			}
			form.ClientSecret = clientSecret
		}
	}

	serverKey := oauth2_provider.DefaultSigningKey
	clientKey := serverKey
	if serverKey.IsSymmetric() {
		var err error
		clientKey, err = oauth2_provider.CreateJWTSigningKey(serverKey.SigningMethod().Alg(), []byte(form.ClientSecret))
		if err != nil {
			handleAccessTokenError(ctx, op, oauth2_provider.AccessTokenError{
				ErrorCode:        oauth2_provider.AccessTokenErrorCodeInvalidRequest,
				ErrorDescription: "Error creating signing key",
			})
			return
		}
	}

	switch form.GrantType {
	case "refresh_token":
		handleRefreshToken(ctx, op, form, serverKey, clientKey)
	case "authorization_code":
		handleAuthorizationCode(ctx, op, form, serverKey, clientKey)
	default:
		handleAccessTokenError(ctx, op, oauth2_provider.AccessTokenError{
			ErrorCode:        oauth2_provider.AccessTokenErrorCodeUnsupportedGrantType,
			ErrorDescription: "Only refresh_token or authorization_code grant type is supported",
		})
	}
}

func isRefreshTokenUsed(grant *auth.OAuth2Grant, token *oauth2_provider.Token) bool {
	return setting.OAuth2.InvalidateRefreshTokens && (grant.Counter != token.Counter || token.Counter == 0)
}

func handleRefreshToken(ctx *context.Context, op *webop.Op, form forms.AccessTokenForm, serverKey, clientKey oauth2_provider.JWTSigningKey) {
	app, err := auth.GetOAuth2ApplicationByClientID(ctx, form.ClientID)
	if err != nil {
		if !auth.IsErrOauthClientIDInvalid(err) {
			op.Error(err)
		}
		handleAccessTokenError(ctx, op, oauth2_provider.AccessTokenError{
			ErrorCode:        oauth2_provider.AccessTokenErrorCodeInvalidClient,
			ErrorDescription: fmt.Sprintf("cannot load client with client id: %q", form.ClientID),
		})
		return
	}
	clientSecretValid := app.ValidateClientSecret([]byte(form.ClientSecret))
	op.SetWebAttrs(attribute.Int64("oauth2_app_id", app.ID), attribute.Bool("app_is_confidential", app.ConfidentialClient), attribute.Bool("client_secret_valid", clientSecretValid))
	// "The authorization server MUST ... require client authentication for confidential clients"
	// https://datatracker.ietf.org/doc/html/rfc6749#section-6
	if app.ConfidentialClient && !clientSecretValid {
		errorDescription := "invalid client secret"
		if form.ClientSecret == "" {
			errorDescription = "invalid empty client secret"
		}
		// "invalid_client ... Client authentication failed"
		// https://datatracker.ietf.org/doc/html/rfc6749#section-5.2
		handleAccessTokenError(ctx, op, oauth2_provider.AccessTokenError{
			ErrorCode:        oauth2_provider.AccessTokenErrorCodeInvalidClient,
			ErrorDescription: errorDescription,
		})
		return
	}

	token, err := oauth2_provider.ParseToken(form.RefreshToken, serverKey)
	if err == nil {
		op.SetWebAttrs(attribute.Int64("grant_id", token.GrantID), attribute.Int64("token_counter", token.Counter))
	}
	if err != nil || token.Kind != oauth2_provider.KindRefreshToken {
		handleAccessTokenError(ctx, op, oauth2_provider.AccessTokenError{
			ErrorCode:        oauth2_provider.AccessTokenErrorCodeUnauthorizedClient,
			ErrorDescription: "unable to parse refresh token",
		})
		return
	}
	// get grant before increasing counter
	grant, err := auth.GetOAuth2GrantByID(ctx, token.GrantID)
	if err != nil {
		op.Error(err)
	}
	if grant != nil {
		op.SetWebAttrs(attribute.Int64("grant_app_id", grant.ApplicationID), attribute.Int64("grant_counter_before", grant.Counter), attribute.Int64("user_id", grant.UserID))
	}
	if err != nil || grant == nil {
		handleAccessTokenError(ctx, op, oauth2_provider.AccessTokenError{
			ErrorCode:        oauth2_provider.AccessTokenErrorCodeInvalidGrant,
			ErrorDescription: "grant does not exist",
		})
		return
	}
	if grant.ApplicationID != app.ID {
		handleAccessTokenError(ctx, op, oauth2_provider.AccessTokenError{
			ErrorCode:        oauth2_provider.AccessTokenErrorCodeInvalidGrant,
			ErrorDescription: "refresh token belongs to a different client",
		})
		return
	}

	// check if token got already used
	if isRefreshTokenUsed(grant, token) {
		handleAccessTokenError(ctx, op, oauth2_provider.AccessTokenError{
			ErrorCode:        oauth2_provider.AccessTokenErrorCodeUnauthorizedClient,
			ErrorDescription: "token was already used",
		})
		log.Warn("A client tried to use a refresh token for grant_id = %d was used twice!", grant.ID)
		return
	}
	accessToken, tokenErr := oauth2_provider.NewAccessTokenResponse(ctx, grant, serverKey, clientKey)
	if tokenErr != nil {
		handleIssueError(op, tokenErr)
		handleAccessTokenError(ctx, op, *tokenErr)
		return
	}
	op.SetWebAttrs(attribute.Int64("grant_counter_after", grant.Counter))
	op.Outcome("issued")
	ctx.JSON(http.StatusOK, accessToken)
}

func handleAuthorizationCode(ctx *context.Context, op *webop.Op, form forms.AccessTokenForm, serverKey, clientKey oauth2_provider.JWTSigningKey) {
	app, err := auth.GetOAuth2ApplicationByClientID(ctx, form.ClientID)
	if err != nil {
		if !auth.IsErrOauthClientIDInvalid(err) {
			op.Error(err)
		}
		handleAccessTokenError(ctx, op, oauth2_provider.AccessTokenError{
			ErrorCode:        oauth2_provider.AccessTokenErrorCodeInvalidClient,
			ErrorDescription: fmt.Sprintf("cannot load client with client id: '%s'", form.ClientID),
		})
		return
	}
	clientSecretValid := app.ValidateClientSecret([]byte(form.ClientSecret))
	op.SetWebAttrs(
		attribute.Int64("oauth2_app_id", app.ID),
		attribute.Bool("app_is_confidential", app.ConfidentialClient),
		attribute.Bool("client_secret_valid", clientSecretValid),
		attribute.Int64("code_verifier_length", int64(len(form.CodeVerifier))),
	)
	if app.ConfidentialClient && !clientSecretValid {
		errorDescription := "invalid client secret"
		if form.ClientSecret == "" {
			errorDescription = "invalid empty client secret"
		}
		handleAccessTokenError(ctx, op, oauth2_provider.AccessTokenError{
			ErrorCode:        oauth2_provider.AccessTokenErrorCodeUnauthorizedClient,
			ErrorDescription: errorDescription,
		})
		return
	}
	if form.RedirectURI != "" && !app.ContainsRedirectURI(form.RedirectURI) {
		handleAccessTokenError(ctx, op, oauth2_provider.AccessTokenError{
			ErrorCode:        oauth2_provider.AccessTokenErrorCodeUnauthorizedClient,
			ErrorDescription: "unexpected redirect URI",
		})
		return
	}
	authorizationCode, err := auth.GetOAuth2AuthorizationByCode(ctx, form.Code)
	if err != nil {
		op.Error(err)
	}
	if authorizationCode != nil {
		op.SetWebAttrs(
			attribute.String("code_challenge_method", authorizationCode.CodeChallengeMethod),
			attribute.Bool("code_expired", authorizationCode.IsExpired()),
			attribute.Bool("code_redirect_uri_matches", authorizationCode.RedirectURI == "" || form.RedirectURI == authorizationCode.RedirectURI),
		)
		if authorizationCode.Grant != nil {
			op.SetWebAttrs(attribute.Int64("grant_id", authorizationCode.Grant.ID), attribute.Int64("grant_app_id", authorizationCode.Grant.ApplicationID), attribute.Int64("user_id", authorizationCode.Grant.UserID))
		}
	}
	if err != nil || authorizationCode == nil {
		handleAccessTokenError(ctx, op, oauth2_provider.AccessTokenError{
			ErrorCode:        oauth2_provider.AccessTokenErrorCodeUnauthorizedClient,
			ErrorDescription: "client is not authorized",
		})
		return
	}
	if authorizationCode.IsExpired() {
		_ = authorizationCode.Invalidate(ctx)
		handleAccessTokenError(ctx, op, oauth2_provider.AccessTokenError{
			ErrorCode:        oauth2_provider.AccessTokenErrorCodeInvalidGrant,
			ErrorDescription: "authorization code expired",
		})
		return
	}
	// check if code verifier authorizes the client, PKCE support
	if !authorizationCode.ValidateCodeChallenge(form.CodeVerifier) {
		handleAccessTokenError(ctx, op, oauth2_provider.AccessTokenError{
			ErrorCode:        oauth2_provider.AccessTokenErrorCodeUnauthorizedClient,
			ErrorDescription: "failed PKCE code challenge",
		})
		return
	}
	if authorizationCode.RedirectURI != "" && form.RedirectURI != authorizationCode.RedirectURI {
		handleAccessTokenError(ctx, op, oauth2_provider.AccessTokenError{
			ErrorCode:        oauth2_provider.AccessTokenErrorCodeInvalidGrant,
			ErrorDescription: "redirect_uri differs from the original authorization request",
		})
		return
	}
	// check if granted for this application
	if authorizationCode.Grant.ApplicationID != app.ID {
		handleAccessTokenError(ctx, op, oauth2_provider.AccessTokenError{
			ErrorCode:        oauth2_provider.AccessTokenErrorCodeInvalidGrant,
			ErrorDescription: "invalid grant",
		})
		return
	}
	// remove token from database to deny duplicate usage
	if err := authorizationCode.Invalidate(ctx); err != nil {
		errDescription := "cannot process your request"
		errCode := oauth2_provider.AccessTokenErrorCodeInvalidRequest
		if errors.Is(err, auth.ErrOAuth2AuthorizationCodeInvalidated) {
			errDescription = "authorization code already used"
			errCode = oauth2_provider.AccessTokenErrorCodeInvalidGrant
		} else {
			op.Error(err)
		}
		handleAccessTokenError(ctx, op, oauth2_provider.AccessTokenError{
			ErrorCode:        errCode,
			ErrorDescription: errDescription,
		})
		return
	}
	resp, tokenErr := oauth2_provider.NewAccessTokenResponse(ctx, authorizationCode.Grant, serverKey, clientKey)
	if tokenErr != nil {
		handleIssueError(op, tokenErr)
		handleAccessTokenError(ctx, op, *tokenErr)
		return
	}
	// send successful response
	op.Outcome("issued")
	ctx.JSON(http.StatusOK, resp)
}

// handleIssueError fails the event where issuing a token for a validated grant broke on our side.
func handleIssueError(op *webop.Op, tokenErr *oauth2_provider.AccessTokenError) {
	if tokenErr.ErrorDescription == "user is not allowed to sign in" {
		op.Outcome("refused_user_not_allowed")
		return
	}
	op.Error(tokenErr)
}

func handleAccessTokenError(ctx *context.Context, op *webop.Op, acErr oauth2_provider.AccessTokenError) {
	op.SetWebAttrs(attribute.String("oauth2_error_code", string(acErr.ErrorCode)), attribute.String("oauth2_error_description", acErr.ErrorDescription))
	if !op.HasOutcome() {
		op.Outcome("refused_" + string(acErr.ErrorCode))
	}
	ctx.JSON(http.StatusBadRequest, acErr)
}

func handleServerError(ctx *context.Context, op *webop.Op, state, redirectURI string) {
	handleAuthorizeError(ctx, op, AuthorizeError{
		ErrorCode:        ErrorCodeServerError,
		ErrorDescription: "A server error occurred",
		State:            state,
	}, redirectURI)
}

func handleAuthorizeError(ctx *context.Context, op *webop.Op, authErr AuthorizeError, redirectURI string) {
	op.SetWebAttrs(attribute.String("oauth2_error_code", string(authErr.ErrorCode)))
	if authErr.ErrorCode == ErrorCodeServerError {
		op.Fail(authErr)
	}
	if redirectURI == "" {
		log.Warn("Authorization failed: %v", authErr.ErrorDescription)
		ctx.Data["Error"] = authErr
		ctx.HTML(http.StatusBadRequest, tplGrantError)
		return
	}
	redirect, err := url.Parse(redirectURI)
	if err != nil {
		ctx.ServerError("url.Parse", err)
		return
	}
	q := redirect.Query()
	q.Set("error", string(authErr.ErrorCode))
	q.Set("error_description", authErr.ErrorDescription)
	q.Set("state", authErr.State)
	redirect.RawQuery = q.Encode()
	ctx.Redirect(redirect.String(), http.StatusSeeOther)
}
