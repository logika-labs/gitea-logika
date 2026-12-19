// Copyright 2014 The Gogs Authors. All rights reserved.
// Copyright 2018 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package user

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	audit_model "gitea.dev/models/audit"
	auth_model "gitea.dev/models/auth"
	"gitea.dev/models/db"
	"gitea.dev/modules/setting"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/util"
	"gitea.dev/modules/web"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/audit"
	"gitea.dev/services/context"
	"gitea.dev/services/convert"
	"gitea.dev/services/forms"

	"go.opentelemetry.io/otel/attribute"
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
	span := utils.StartAPISpan(ctx, "api_user_list", attribute.String("api_operation", "user.ListAccessTokens"))
	defer span.End()

	opts := auth_model.ListAccessTokensOptions{UserID: ctx.ContextUser.ID, ListOptions: utils.GetListOptions(ctx)}

	tokens, count, err := db.FindAndCount[auth_model.AccessToken](ctx, opts)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	apiTokens := make([]*api.AccessToken, len(tokens))
	otherOwner := 0
	for i := range tokens {
		if tokens[i].UID != ctx.ContextUser.ID {
			otherOwner++
		}
		apiTokens[i] = &api.AccessToken{
			ID:             tokens[i].ID,
			Name:           tokens[i].Name,
			TokenLastEight: tokens[i].TokenLastEight,
			Scopes:         tokens[i].Scope.StringSlice(),
			Created:        tokens[i].CreatedUnix.AsTime(),
			Updated:        tokens[i].UpdatedUnix.AsTime(),
		}
	}

	span.LogAPIAttrs(listAttrs(ctx, ctx.ContextUser.ID, opts.PageSize, len(apiTokens), count, otherOwner, 0)...)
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
	span := utils.StartAPISpan(ctx, "api_user_create_access_token")
	defer span.End()

	form := web.GetForm[*api.CreateAccessTokenOption](ctx)

	t := &auth_model.AccessToken{
		UID:  ctx.ContextUser.ID,
		Name: form.Name,
	}
	span.LogAPIAttrs(attribute.Int64("user_id", ctx.ContextUser.ID), attribute.Bool("actor_is_admin", ctx.IsUserSiteAdmin()),
		attribute.StringSlice("new_token_scopes_requested", form.Scopes))
	if parent, ok := ctx.Data["ApiTokenScope"].(auth_model.AccessTokenScope); ok {
		span.LogAPIAttrs(attribute.StringSlice("token_scopes", parent.StringSlice()))
	}

	exist, err := auth_model.AccessTokenByNameExists(ctx, t)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	if exist {
		span.Outcome("refused_name_taken")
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
	if hasApiTokenScope {
		hasScope, err := apiTokenScope.CanCreateChildScope(scope)
		if err != nil {
			ctx.APIErrorInternal(err)
			return
		}
		if !hasScope {
			span.Outcome("refused_broader_scope")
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
	if stored, err := auth_model.GetAccessTokenByID(ctx, t.ID, ctx.ContextUser.ID); err != nil {
		span.Fail(err)
	} else {
		span.LogAPIAttrs(attribute.StringSlice("new_token_scopes_after", stored.Scope.StringSlice()), attribute.Int64("token_owner_id_after", stored.UID))
	}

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
	span := utils.StartAPISpan(ctx, "api_user_delete_access_token")
	defer span.End()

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
	span.LogAPIAttrs(attribute.Int64("user_id", ctx.ContextUser.ID), attribute.Int64("token_id", t.ID), attribute.Int64("token_owner_id", t.UID))

	if err := auth_model.DeleteAccessTokenByID(ctx, t.ID, ctx.ContextUser.ID); err != nil {
		ctx.APIErrorAuto(err)
		return
	}
	if _, err := auth_model.GetAccessTokenByID(ctx, t.ID, ctx.ContextUser.ID); err == nil {
		span.LogAPIAttrs(attribute.Bool("token_exists_after", true))
	} else if errors.Is(err, util.ErrNotExist) {
		span.LogAPIAttrs(attribute.Bool("token_exists_after", false))
	} else {
		span.Fail(err)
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
	span := utils.StartAPISpan(ctx, "api_user_create_oauth2_application")
	defer span.End()

	data := web.GetForm[*api.CreateOAuth2ApplicationOptions](ctx)
	span.LogAPIAttrs(attribute.Int("oauth2_redirect_uri_count", len(data.RedirectURIs)), attribute.Bool("oauth2_app_confidential_requested", data.ConfidentialClient))
	span.LogAPIAttrs(redirectURIAttrs(data.RedirectURIs)...)
	if invalidURI := forms.DetectInvalidOAuth2ApplicationRedirectURI(data.RedirectURIs); invalidURI != "" {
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
		span.Fail(err) // a database error answered 400
		ctx.APIError(http.StatusBadRequest, "error creating oauth2 application")
		return
	}
	logStoredOAuth2App(ctx, span, app.ID)
	secret, err := app.GenerateClientSecret(ctx)
	if err != nil {
		span.Fail(err)
		ctx.APIError(http.StatusBadRequest, "error creating application secret")
		return
	}
	app.ClientSecret = secret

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
	span := utils.StartAPISpan(ctx, "api_user_list", attribute.String("api_operation", "user.ListOauth2Applications"))
	defer span.End()

	listOptions := utils.GetListOptions(ctx)
	apps, total, err := db.FindAndCount[auth_model.OAuth2Application](ctx, auth_model.FindOAuth2ApplicationsOptions{
		ListOptions: listOptions,
		OwnerID:     ctx.Doer.ID,
	})
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	apiApps := make([]*api.OAuth2Application, len(apps))
	otherOwner := 0
	for i := range apps {
		if apps[i].UID != ctx.Doer.ID {
			otherOwner++
		}
		apiApps[i] = convert.ToOAuth2Application(apps[i])
		apiApps[i].ClientSecret = "" // Hide secret on application list
	}

	span.LogAPIAttrs(listAttrs(ctx, ctx.Doer.ID, listOptions.PageSize, len(apiApps), total, otherOwner, 0)...)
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
	span := utils.StartAPISpan(ctx, "api_user_delete_oauth2_application")
	defer span.End()

	appID := ctx.PathParamInt64("id")
	app, err := auth_model.GetOAuth2ApplicationByID(ctx, appID)
	if err != nil {
		if auth_model.IsErrOAuthApplicationNotFound(err) {
			ctx.APIErrorNotFound()
		} else {
			ctx.APIErrorInternal(err)
		}
		return
	}
	span.LogAPIAttrs(attribute.Int64("oauth2_app_id", app.ID), attribute.Int64("oauth2_app_owner_id", app.UID))
	defer func() {
		if left, err := db.GetEngine(ctx).ID(appID).Count(new(auth_model.OAuth2Application)); err != nil {
			span.Fail(err)
		} else {
			span.LogAPIAttrs(attribute.Int64("oauth2_app_rows_left", left))
		}
	}()
	if err := auth_model.DeleteOAuth2Application(ctx, appID, ctx.Doer.ID); err != nil {
		if auth_model.IsErrOAuthApplicationNotFound(err) {
			ctx.APIErrorNotFound()
		} else {
			ctx.APIErrorInternal(err)
		}
		return
	}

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
	span := utils.StartAPISpan(ctx, "api_user_read", attribute.String("api_operation", "user.GetOauth2Application"))
	defer span.End()

	appID := ctx.PathParamInt64("id")
	app, err := auth_model.GetOAuth2ApplicationByID(ctx, appID)
	if err != nil {
		if auth_model.IsErrOauthClientIDInvalid(err) || auth_model.IsErrOAuthApplicationNotFound(err) {
			ctx.APIErrorNotFound()
		} else {
			ctx.APIErrorInternal(err)
		}
		return
	}
	span.LogAPIAttrs(attribute.Int64("oauth2_app_id", app.ID), attribute.Int64("oauth2_app_owner_id", app.UID))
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
	span := utils.StartAPISpan(ctx, "api_user_update_oauth2_application")
	defer span.End()

	appID := ctx.PathParamInt64("id")

	data := web.GetForm[*api.CreateOAuth2ApplicationOptions](ctx)
	span.LogAPIAttrs(attribute.Int64("oauth2_app_id", appID), attribute.Int("oauth2_redirect_uri_count", len(data.RedirectURIs)), attribute.Bool("oauth2_app_confidential_requested", data.ConfidentialClient))
	span.LogAPIAttrs(redirectURIAttrs(data.RedirectURIs)...)
	if found, err := auth_model.GetOAuth2ApplicationByID(ctx, appID); err == nil {
		span.LogAPIAttrs(attribute.Int64("oauth2_app_owner_id", found.UID))
	}
	if invalidURI := forms.DetectInvalidOAuth2ApplicationRedirectURI(data.RedirectURIs); invalidURI != "" {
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
	logStoredOAuth2App(ctx, span, app.ID)
	app.ClientSecret, err = app.GenerateClientSecret(ctx)
	if err != nil {
		span.Fail(err) // a database error answered 400
		ctx.APIError(http.StatusBadRequest, "error updating application secret")
		return
	}

	audit.Record(ctx, audit_model.UserOAuth2ApplicationUpdate, ctx.Doer, "oauth2_application", app.Name)

	ctx.JSON(http.StatusOK, convert.ToOAuth2Application(app))
}

// logStoredOAuth2App reads the application back, so the rule sees what was stored rather than what was meant.
func logStoredOAuth2App(ctx *context.APIContext, span *utils.APISpan, id int64) {
	stored, err := auth_model.GetOAuth2ApplicationByID(ctx, id)
	if err != nil {
		span.Fail(err)
		return
	}
	span.LogAPIAttrs(
		attribute.Int64("oauth2_app_id", stored.ID),
		attribute.Int64("oauth2_app_owner_id_after", stored.UID),
		attribute.Int("oauth2_redirect_uri_count_after", len(stored.RedirectURIs)),
		attribute.Bool("oauth2_app_confidential_after", stored.ConfidentialClient),
	)
}

func redirectURIAttrs(uris []string) []attribute.KeyValue {
	nonHTTP, customAllowed := 0, 0
	for _, u := range uris {
		scheme, _, _ := strings.Cut(u, ":")
		if s := strings.ToLower(scheme); s == "http" || s == "https" {
			continue
		}
		nonHTTP++
		if slices.Contains(setting.OAuth2.CustomSchemes, scheme) {
			customAllowed++
		}
	}
	return []attribute.KeyValue{
		attribute.Int("oauth2_redirect_uri_non_http_count", nonHTTP),
		attribute.Int("oauth2_redirect_uri_custom_allowed_count", customAllowed),
		attribute.Bool("oauth2_custom_schemes_allowed", len(setting.OAuth2.CustomSchemes) > 0),
	}
}
