// Copyright 2014 The Gogs Authors. All rights reserved.
// Copyright 2018 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package user

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	audit_model "gitea.dev/models/audit"
	auth_model "gitea.dev/models/auth"
	"gitea.dev/models/db"
	"gitea.dev/modules/logika"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/web"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/audit"
	"gitea.dev/services/context"
	"gitea.dev/services/convert"
	"gitea.dev/services/forms"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// ListAccessTokens list all the access tokens
func ListAccessTokens(ctx *context.APIContext) {
	// swagger:operation GET /users/{username}/tokens user userGetTokens
	// ---
	// summary: List the authenticated user's access tokens
	// produces:
	// - application/json
	// parameters:
	// - name: username
	//   in: path
	//   description: username of to user whose access tokens are to be listed
	//   type: string
	//   required: true
	// - name: page
	//   in: query
	//   description: page number of results to return (1-based)
	//   type: integer
	// - name: limit
	//   in: query
	//   description: page size of results
	//   type: integer
	// responses:
	//   "200":
	//     "$ref": "#/responses/AccessTokenList"
	//   "403":
	//     "$ref": "#/responses/forbidden"

	span := utils.StartAction(ctx, "api_token_list",
		attribute.Int64("user_id", ctx.Doer.ID),
		attribute.Bool("doer_is_site_admin", ctx.IsUserSiteAdmin()),
		attribute.Int64("token_owner_id", ctx.ContextUser.ID))
	defer utils.EndAction(ctx, span)

	opts := auth_model.ListAccessTokensOptions{UserID: ctx.ContextUser.ID, ListOptions: utils.GetListOptions(ctx)}

	tokens, count, err := db.FindAndCount[auth_model.AccessToken](ctx, opts)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	foreign := 0
	for _, t := range tokens {
		if t.UID != ctx.ContextUser.ID {
			foreign++
		}
	}
	span.SetAttributes(attribute.Int("tokens_listed", len(tokens)), attribute.Int64("tokens_total", count),
		attribute.Int("tokens_listed_of_other_owners", foreign))

	apiTokens := make([]*api.AccessToken, len(tokens))
	for i := range tokens {
		apiTokens[i] = &api.AccessToken{
			ID:             tokens[i].ID,
			Name:           tokens[i].Name,
			TokenLastEight: tokens[i].TokenLastEight,
			Scopes:         tokens[i].Scope.StringSlice(),
			Created:        tokens[i].CreatedUnix.AsTime(),
			Updated:        tokens[i].UpdatedUnix.AsTime(),
		}
	}

	ctx.SetTotalCountHeader(count)
	ctx.JSON(http.StatusOK, &apiTokens)
}

// CreateAccessToken create access tokens
func CreateAccessToken(ctx *context.APIContext) {
	// swagger:operation POST /users/{username}/tokens user userCreateToken
	// ---
	// summary: Create an access token
	// consumes:
	// - application/json
	// produces:
	// - application/json
	// parameters:
	// - name: username
	//   in: path
	//   description: username of the user whose token is to be created
	//   required: true
	//   type: string
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/CreateAccessTokenOption"
	// responses:
	//   "201":
	//     "$ref": "#/responses/AccessToken"
	//   "400":
	//     "$ref": "#/responses/error"
	//   "403":
	//     "$ref": "#/responses/forbidden"

	form := web.GetForm[*api.CreateAccessTokenOption](ctx)

	span := utils.StartAction(ctx, "api_token_create",
		attribute.Int64("user_id", ctx.Doer.ID),
		attribute.Bool("doer_is_site_admin", ctx.IsUserSiteAdmin()),
		attribute.Int64("token_owner_id", ctx.ContextUser.ID),
		attribute.Int("token_scopes_requested", len(form.Scopes)))
	defer utils.EndAction(ctx, span)

	t := &auth_model.AccessToken{
		UID:  ctx.ContextUser.ID,
		Name: form.Name,
	}

	exist, err := auth_model.AccessTokenByNameExists(ctx, t)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	if exist {
		ctx.APIError(http.StatusBadRequest, "access token name has been used already")
		return
	}

	scope, err := auth_model.AccessTokenScope(strings.Join(form.Scopes, ",")).Normalize()
	if err != nil {
		ctx.APIError(http.StatusBadRequest, fmt.Sprintf("invalid access token scope provided: %v", err))
		return
	}
	if scope == "" {
		ctx.APIError(http.StatusBadRequest, "access token must have a scope")
		return
	}
	t.Scope = scope

	// a token-authenticated request must not mint a token with a broader scope than its own
	apiTokenScope, hasApiTokenScope := ctx.Data["ApiTokenScope"].(auth_model.AccessTokenScope)
	span.SetAttributes(attribute.String("token_scope_requested", string(scope)), attribute.Bool("created_by_token", hasApiTokenScope))
	if hasApiTokenScope {
		hasScope, err := apiTokenScope.CanCreateChildScope(scope)
		if err != nil {
			ctx.APIErrorInternal(err)
			return
		}
		span.SetAttributes(attribute.String("authenticating_token_scope", string(apiTokenScope)), attribute.Bool("parent_token_allows_scope", hasScope))
		if !hasScope {
			ctx.APIError(http.StatusForbidden, "cannot create an access token with a broader scope than the authenticating token")
			return
		}
		// a public-only token must not mint a token that drops the public-only restriction
		if t.Scope, err = t.Scope.EnforcePublicOnlyFrom(apiTokenScope); err != nil {
			ctx.APIErrorInternal(err)
			return
		}
	}

	if err := auth_model.NewAccessToken(ctx, t); err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	audit.Record(ctx, audit_model.UserAccessTokenAdd, ctx.ContextUser, "token", t.Name, "token_scope", t.Scope)

	ctx.JSON(http.StatusCreated, &api.AccessToken{
		Name:           t.Name,
		Token:          t.Token,
		ID:             t.ID,
		TokenLastEight: t.TokenLastEight,
		Scopes:         t.Scope.StringSlice(),
	})
}

// DeleteAccessToken delete access tokens
func DeleteAccessToken(ctx *context.APIContext) {
	// swagger:operation DELETE /users/{username}/tokens/{token} user userDeleteAccessToken
	// ---
	// summary: delete an access token
	// produces:
	// - application/json
	// parameters:
	// - name: username
	//   in: path
	//   description: username of the user whose token is to be deleted
	//   type: string
	//   required: true
	// - name: token
	//   in: path
	//   description: token to be deleted, identified by ID and if not available by name
	//   type: string
	//   required: true
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "422":
	//     "$ref": "#/responses/error"

	span := utils.StartAction(ctx, "api_token_delete",
		attribute.Int64("user_id", ctx.Doer.ID),
		attribute.Bool("doer_is_site_admin", ctx.IsUserSiteAdmin()),
		attribute.Int64("token_owner_id", ctx.ContextUser.ID))
	defer utils.EndAction(ctx, span)

	token := ctx.PathParam("id")
	tokenID, _ := strconv.ParseInt(token, 0, 64)

	if tokenID == 0 {
		tokens, err := db.Find[auth_model.AccessToken](ctx, auth_model.ListAccessTokensOptions{
			Name:   token,
			UserID: ctx.ContextUser.ID,
		})
		if err != nil {
			ctx.APIErrorInternal(err)
			return
		}

		switch len(tokens) {
		case 0:
			ctx.APIErrorNotFound()
			return
		case 1:
			tokenID = tokens[0].ID
		default:
			ctx.APIError(http.StatusUnprocessableEntity, fmt.Sprintf("multiple matches for token name '%s'", token))
			return
		}
	}

	t, err := auth_model.GetAccessTokenByID(ctx, tokenID, ctx.ContextUser.ID)
	if err != nil {
		ctx.APIErrorAuto(err)
		return
	}

	if err := auth_model.DeleteAccessTokenByID(ctx, t.ID, ctx.ContextUser.ID); err != nil {
		ctx.APIErrorAuto(err)
		return
	}

	audit.Record(ctx, audit_model.UserAccessTokenRemove, ctx.ContextUser, "token", t.Name)

	ctx.Status(http.StatusNoContent)
}

// CreateOauth2Application is the handler to create a new OAuth2 Application for the authenticated user
func CreateOauth2Application(ctx *context.APIContext) {
	// swagger:operation POST /user/applications/oauth2 user userCreateOAuth2Application
	// ---
	// summary: creates a new OAuth2 application
	// produces:
	// - application/json
	// parameters:
	// - name: body
	//   in: body
	//   required: true
	//   schema:
	//     "$ref": "#/definitions/CreateOAuth2ApplicationOptions"
	// responses:
	//   "201":
	//     "$ref": "#/responses/OAuth2Application"
	//   "400":
	//     "$ref": "#/responses/error"

	data := web.GetForm[*api.CreateOAuth2ApplicationOptions](ctx)
	span := utils.StartAction(ctx, "api_oauth2_app",
		attribute.Int64("user_id", ctx.Doer.ID),
		attribute.String("oauth2_app_action", "create"),
		attribute.Int("oauth2_redirect_uris_requested", len(data.RedirectURIs)),
		attribute.Bool("oauth2_confidential_requested", data.ConfidentialClient),
		attribute.Bool("oauth2_skip_consent_requested", data.SkipSecondaryAuthorization))
	defer utils.EndAction(ctx, span)
	invalidURI := forms.DetectInvalidOAuth2ApplicationRedirectURI(data.RedirectURIs)
	span.SetAttributes(attribute.Bool("oauth2_redirect_uri_invalid", invalidURI != ""))
	if invalidURI != "" {
		ctx.APIError(http.StatusBadRequest, "invalid redirect URI: "+invalidURI)
		return
	}
	app, err := auth_model.CreateOAuth2Application(ctx, auth_model.CreateOAuth2ApplicationOptions{
		Name:                       data.Name,
		UserID:                     ctx.Doer.ID,
		RedirectURIs:               data.RedirectURIs,
		ConfidentialClient:         data.ConfidentialClient,
		SkipSecondaryAuthorization: data.SkipSecondaryAuthorization,
	})
	if err != nil {
		ctx.APIError(http.StatusBadRequest, "error creating oauth2 application")
		return
	}
	secret, err := app.GenerateClientSecret(ctx)
	if err != nil {
		ctx.APIError(http.StatusBadRequest, "error creating application secret")
		return
	}
	app.ClientSecret = secret
	recordStoredOauth2App(ctx, span, app.ID)

	audit.Record(ctx, audit_model.UserOAuth2ApplicationAdd, ctx.Doer, "oauth2_application", app.Name)

	ctx.JSON(http.StatusCreated, convert.ToOAuth2Application(app))
}

// ListOauth2Applications list all the Oauth2 application
func ListOauth2Applications(ctx *context.APIContext) {
	// swagger:operation GET /user/applications/oauth2 user userGetOauth2Application
	// ---
	// summary: List the authenticated user's oauth2 applications
	// produces:
	// - application/json
	// parameters:
	// - name: page
	//   in: query
	//   description: page number of results to return (1-based)
	//   type: integer
	// - name: limit
	//   in: query
	//   description: page size of results
	//   type: integer
	// responses:
	//   "200":
	//     "$ref": "#/responses/OAuth2ApplicationList"

	span := utils.StartAction(ctx, "api_oauth2_app",
		attribute.Int64("user_id", ctx.Doer.ID),
		attribute.String("oauth2_app_action", "list"))
	defer utils.EndAction(ctx, span)
	apps, total, err := db.FindAndCount[auth_model.OAuth2Application](ctx, auth_model.FindOAuth2ApplicationsOptions{
		ListOptions: utils.GetListOptions(ctx),
		OwnerID:     ctx.Doer.ID,
	})
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	foreign := 0
	for _, app := range apps {
		if app.UID != ctx.Doer.ID {
			foreign++
		}
	}
	span.SetAttributes(attribute.Int("oauth2_apps_listed", len(apps)), attribute.Int64("oauth2_apps_total", total),
		attribute.Int("oauth2_apps_listed_of_other_owners", foreign))

	apiApps := make([]*api.OAuth2Application, len(apps))
	for i := range apps {
		apiApps[i] = convert.ToOAuth2Application(apps[i])
		apiApps[i].ClientSecret = "" // Hide secret on application list
	}

	ctx.SetTotalCountHeader(total)
	ctx.JSON(http.StatusOK, &apiApps)
}

// DeleteOauth2Application delete OAuth2 Application
func DeleteOauth2Application(ctx *context.APIContext) {
	// swagger:operation DELETE /user/applications/oauth2/{id} user userDeleteOAuth2Application
	// ---
	// summary: delete an OAuth2 Application
	// produces:
	// - application/json
	// parameters:
	// - name: id
	//   in: path
	//   description: token to be deleted
	//   type: integer
	//   format: int64
	//   required: true
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "404":
	//     "$ref": "#/responses/notFound"
	appID := ctx.PathParamInt64("id")
	span := utils.StartAction(ctx, "api_oauth2_app",
		attribute.Int64("user_id", ctx.Doer.ID),
		attribute.String("oauth2_app_action", "delete"),
		attribute.Int64("oauth2_application_id", appID))
	defer utils.EndAction(ctx, span)
	app, err := auth_model.GetOAuth2ApplicationByID(ctx, appID)
	if err != nil {
		if auth_model.IsErrOAuthApplicationNotFound(err) {
			ctx.APIErrorNotFound()
		} else {
			ctx.APIErrorInternal(err)
		}
		return
	}
	span.SetAttributes(attribute.Int64("oauth2_app_owner_id", app.UID))
	if err := auth_model.DeleteOAuth2Application(ctx, appID, ctx.Doer.ID); err != nil {
		if auth_model.IsErrOAuthApplicationNotFound(err) {
			ctx.APIErrorNotFound()
		} else {
			ctx.APIErrorInternal(err)
		}
		return
	}

	_, remainErr := auth_model.GetOAuth2ApplicationByID(ctx, appID)
	span.SetAttributes(attribute.Bool("oauth2_app_remaining", remainErr == nil))

	audit.Record(ctx, audit_model.UserOAuth2ApplicationRemove, ctx.Doer, "oauth2_application", app.Name)

	ctx.Status(http.StatusNoContent)
}

// GetOauth2Application get OAuth2 Application
func GetOauth2Application(ctx *context.APIContext) {
	// swagger:operation GET /user/applications/oauth2/{id} user userGetOAuth2Application
	// ---
	// summary: get an OAuth2 Application
	// produces:
	// - application/json
	// parameters:
	// - name: id
	//   in: path
	//   description: Application ID to be found
	//   type: integer
	//   format: int64
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/OAuth2Application"
	//   "404":
	//     "$ref": "#/responses/notFound"
	appID := ctx.PathParamInt64("id")
	span := utils.StartAction(ctx, "api_oauth2_app",
		attribute.Int64("user_id", ctx.Doer.ID),
		attribute.String("oauth2_app_action", "get"),
		attribute.Int64("oauth2_application_id", appID))
	defer utils.EndAction(ctx, span)
	app, err := auth_model.GetOAuth2ApplicationByID(ctx, appID)
	if err != nil {
		if auth_model.IsErrOauthClientIDInvalid(err) || auth_model.IsErrOAuthApplicationNotFound(err) {
			ctx.APIErrorNotFound()
		} else {
			ctx.APIErrorInternal(err)
		}
		return
	}
	span.SetAttributes(attribute.Int64("oauth2_app_owner_id", app.UID))
	if app.UID != ctx.Doer.ID {
		ctx.APIErrorNotFound()
		return
	}

	app.ClientSecret = ""

	ctx.JSON(http.StatusOK, convert.ToOAuth2Application(app))
}

// UpdateOauth2Application update OAuth2 Application
func UpdateOauth2Application(ctx *context.APIContext) {
	// swagger:operation PATCH /user/applications/oauth2/{id} user userUpdateOAuth2Application
	// ---
	// summary: update an OAuth2 Application, this includes regenerating the client secret
	// produces:
	// - application/json
	// parameters:
	// - name: id
	//   in: path
	//   description: application to be updated
	//   type: integer
	//   format: int64
	//   required: true
	// - name: body
	//   in: body
	//   required: true
	//   schema:
	//     "$ref": "#/definitions/CreateOAuth2ApplicationOptions"
	// responses:
	//   "200":
	//     "$ref": "#/responses/OAuth2Application"
	//   "400":
	//     "$ref": "#/responses/error"
	//   "404":
	//     "$ref": "#/responses/notFound"
	appID := ctx.PathParamInt64("id")

	data := web.GetForm[*api.CreateOAuth2ApplicationOptions](ctx)
	span := utils.StartAction(ctx, "api_oauth2_app",
		attribute.Int64("user_id", ctx.Doer.ID),
		attribute.String("oauth2_app_action", "update"),
		attribute.Int64("oauth2_application_id", appID),
		attribute.Int("oauth2_redirect_uris_requested", len(data.RedirectURIs)),
		attribute.Bool("oauth2_confidential_requested", data.ConfidentialClient),
		attribute.Bool("oauth2_skip_consent_requested", data.SkipSecondaryAuthorization))
	defer utils.EndAction(ctx, span)
	invalidURI := forms.DetectInvalidOAuth2ApplicationRedirectURI(data.RedirectURIs)
	span.SetAttributes(attribute.Bool("oauth2_redirect_uri_invalid", invalidURI != ""))
	if invalidURI != "" {
		ctx.APIError(http.StatusBadRequest, "invalid redirect URI: "+invalidURI)
		return
	}

	app, err := auth_model.UpdateOAuth2Application(ctx, auth_model.UpdateOAuth2ApplicationOptions{
		Name:                       data.Name,
		UserID:                     ctx.Doer.ID,
		ID:                         appID,
		RedirectURIs:               data.RedirectURIs,
		ConfidentialClient:         data.ConfidentialClient,
		SkipSecondaryAuthorization: data.SkipSecondaryAuthorization,
	})
	if err != nil {
		if auth_model.IsErrOauthClientIDInvalid(err) || auth_model.IsErrOAuthApplicationNotFound(err) {
			ctx.APIErrorNotFound()
		} else {
			ctx.APIErrorInternal(err)
		}
		return
	}
	app.ClientSecret, err = app.GenerateClientSecret(ctx)
	if err != nil {
		ctx.APIError(http.StatusBadRequest, "error updating application secret")
		return
	}
	recordStoredOauth2App(ctx, span, app.ID)

	audit.Record(ctx, audit_model.UserOAuth2ApplicationUpdate, ctx.Doer, "oauth2_application", app.Name)

	ctx.JSON(http.StatusOK, convert.ToOAuth2Application(app))
}

// recordStoredOauth2App logs what the application row holds once written, read back rather than taken from the request.
func recordStoredOauth2App(ctx *context.APIContext, span trace.Span, appID int64) {
	stored, err := auth_model.GetOAuth2ApplicationByID(ctx, appID)
	if err != nil {
		logika.Fail(span, err)
		return
	}
	span.SetAttributes(attribute.Int64("oauth2_application_id", stored.ID), attribute.Int64("oauth2_app_owner_id", stored.UID),
		attribute.Int("oauth2_redirect_uris_stored", len(stored.RedirectURIs)), attribute.Bool("oauth2_confidential_stored", stored.ConfidentialClient),
		attribute.Bool("oauth2_skip_consent_stored", stored.SkipSecondaryAuthorization))
}
