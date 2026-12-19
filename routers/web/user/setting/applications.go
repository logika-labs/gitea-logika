// Copyright 2014 The Gogs Authors. All rights reserved.
// Copyright 2018 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package setting

import (
	"errors"
	"net/http"
	"strings"

	audit_model "gitea.dev/models/audit"
	auth_model "gitea.dev/models/auth"
	"gitea.dev/models/db"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/templates"
	"gitea.dev/modules/util"
	"gitea.dev/routers/web/webop"
	"gitea.dev/services/audit"
	"gitea.dev/services/context"
	"gitea.dev/services/forms"

	"go.opentelemetry.io/otel/attribute"
)

const (
	tplSettingsApplications templates.TplName = "user/settings/applications"
	tplAccessTokens         templates.TplName = "shared/user/access_tokens"
)

// Applications render manage access token page
func Applications(ctx *context.Context) {
	ctx.Data["Title"] = ctx.Tr("settings.applications")
	ctx.Data["PageIsSettingsApplications"] = true

	loadApplicationsData(ctx)

	ctx.HTML(http.StatusOK, tplSettingsApplications)
}

type AccessTokensPanel struct {
	Tokens          []*auth_model.AccessToken
	ScopeCategories []string
	ScopePublicOnly auth_model.AccessTokenScope
	Link            string
	IsBot           bool
	NewTokenValue   string
}

func NewAccessTokensPanel(ctx *context.Context, owner *user_model.User, link string) *AccessTokensPanel {
	tokens, err := db.Find[auth_model.AccessToken](ctx, auth_model.ListAccessTokensOptions{UserID: owner.ID})
	if err != nil {
		ctx.ServerError("ListAccessTokens", err)
		return nil
	}
	panel := &AccessTokensPanel{
		Tokens:          tokens,
		ScopeCategories: auth_model.GetAccessTokenCategories(),
		ScopePublicOnly: auth_model.AccessTokenScopePublicOnly,
		Link:            link,
		IsBot:           owner.IsTypeBot(),
	}
	if !owner.IsAdmin {
		panel.ScopeCategories = util.SliceRemoveAll(panel.ScopeCategories, "admin")
	}
	return panel
}

// CreateAccessToken handles the panel's create form, which posts to the panel link
func CreateAccessToken(ctx *context.Context, owner *user_model.User) {
	op := webop.StartWebOp(ctx, "web_access_token_create",
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin),
		attribute.Int64("user_id", owner.ID),
		attribute.Bool("user_is_admin", owner.IsAdmin),
	)
	defer op.End()
	form := context.GetFetchActionForm[*forms.NewAccessTokenForm](ctx)
	if form == nil {
		op.Outcome("refused_form_invalid")
		return
	}

	_ = ctx.Req.ParseForm()
	var scopeNames []string
	const accessTokenScopePrefix = "scope-"
	for k, v := range ctx.Req.Form {
		if strings.HasPrefix(k, accessTokenScopePrefix) {
			scopeNames = append(scopeNames, v...)
		}
	}

	op.SetWebAttrs(attribute.String("requested_token_scope", strings.Join(scopeNames, ",")))
	scope, err := auth_model.AccessTokenScope(strings.Join(scopeNames, ",")).Normalize()
	if err != nil {
		op.Outcome("refused_invalid_scope") // an unknown scope name from the client, though ServerError answers it 500
		ctx.ServerError("GetScope", err)
		return
	}
	if !scope.HasPermissionScope() {
		op.Outcome("refused_no_permission_scope")
		ctx.JSONError(ctx.Tr("settings.at_least_one_permission"))
		return
	}

	t := &auth_model.AccessToken{
		UID:   owner.ID,
		Name:  form.Name,
		Scope: scope,
	}

	exist, err := auth_model.AccessTokenByNameExists(ctx, t)
	if err != nil {
		op.Fail(err)
		ctx.ServerError("AccessTokenByNameExists", err)
		return
	}
	if exist {
		op.Outcome("refused_name_taken")
		ctx.JSONErrorWithField(ctx.Tr("settings.generate_token_name_duplicate", t.Name), "name")
		return
	}

	// a token-authenticated request must not mint a token with a broader scope than its own, nor
	// drop the public-only restriction. Web routes accept basic-auth PATs/OAuth tokens too, so this
	// must mirror the REST API guard in routers/api/v1/user/app.go.
	apiTokenScope, hasApiTokenScope := ctx.Data["ApiTokenScope"].(auth_model.AccessTokenScope)
	op.SetWebAttrs(attribute.Bool("via_access_token", hasApiTokenScope))
	if hasApiTokenScope {
		op.SetWebAttrs(attribute.String("token_scope", string(apiTokenScope)))
		hasScope, err := apiTokenScope.CanCreateChildScope(t.Scope)
		if err != nil {
			op.Fail(err)
			ctx.ServerError("CanCreateChildScope", err)
			return
		}
		if !hasScope {
			op.Outcome("refused_broader_than_token")
			ctx.HTTPError(http.StatusForbidden, "cannot create an access token with a broader scope than the authenticating token")
			return
		}
		if t.Scope, err = t.Scope.EnforcePublicOnlyFrom(apiTokenScope); err != nil {
			op.Fail(err)
			ctx.ServerError("EnforcePublicOnlyFrom", err)
			return
		}
	}

	if err := auth_model.NewAccessToken(ctx, t); err != nil {
		op.Fail(err)
		ctx.ServerError("NewAccessToken", err)
		return
	}
	op.SetWebAttrs(attribute.Int64("token_id", t.ID), attribute.Int64("token_owner_id", t.UID), attribute.String("token_scope_stored", string(t.Scope)))
	op.Outcome("created")

	audit.Record(ctx, audit_model.UserAccessTokenAdd, owner, "token", t.Name, "token_scope", t.Scope)

	panel := NewAccessTokensPanel(ctx, owner, ctx.Link)
	if ctx.Written() {
		return
	}
	panel.NewTokenValue = t.Token
	if err := ctx.Render.HTML(ctx.Resp, http.StatusOK, tplAccessTokens, panel, ctx.TemplateContext); err != nil {
		ctx.ServerError("Render", err)
	}
}

// ApplicationsPost response for add user's access token
func ApplicationsPost(ctx *context.Context) {
	CreateAccessToken(ctx, ctx.Doer)
}

// DeleteApplication response for delete user access token
func DeleteApplication(ctx *context.Context) {
	DeleteAccessToken(ctx, ctx.Doer)
}

func DeleteAccessToken(ctx *context.Context, owner *user_model.User) {
	op := webop.StartWebOp(ctx, "web_access_token_delete",
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin),
		attribute.Int64("user_id", owner.ID),
		attribute.Int64("token_id", ctx.FormInt64("id")),
	)
	defer op.End()
	if n, err := db.Count[auth_model.AccessToken](ctx, auth_model.ListAccessTokensOptions{UserID: owner.ID}); err != nil {
		op.Error(err)
	} else {
		op.SetWebAttrs(attribute.Int64("user_tokens_before", n))
	}
	t, err := auth_model.GetAccessTokenByID(ctx, ctx.FormInt64("id"), owner.ID)
	if err != nil {
		if errors.Is(err, util.ErrNotExist) {
			op.Outcome("refused_not_found")
		} else {
			op.Fail(err)
		}
		ctx.Flash.Error("GetAccessTokenByID: " + err.Error())
	} else if err := auth_model.DeleteAccessTokenByID(ctx, t.ID, owner.ID); err != nil {
		op.SetWebAttrs(attribute.Int64("token_owner_id", t.UID))
		if errors.Is(err, util.ErrNotExist) {
			op.Outcome("refused_not_found")
		} else {
			op.Fail(err)
		}
		ctx.Flash.Error("DeleteAccessTokenByID: " + err.Error())
	} else {
		op.SetWebAttrs(attribute.Int64("token_owner_id", t.UID))
		if _, err := auth_model.GetAccessTokenByID(ctx, t.ID, owner.ID); err == nil {
			op.SetWebAttrs(attribute.Bool("token_exists_after", true))
		} else if errors.Is(err, util.ErrNotExist) {
			op.SetWebAttrs(attribute.Bool("token_exists_after", false))
		} else {
			op.Error(err)
		}
		if n, err := db.Count[auth_model.AccessToken](ctx, auth_model.ListAccessTokensOptions{UserID: owner.ID}); err != nil {
			op.Error(err)
		} else {
			op.SetWebAttrs(attribute.Int64("user_tokens_after", n))
		}
		op.Outcome("deleted")
		audit.Record(ctx, audit_model.UserAccessTokenRemove, owner, "token", t.Name)

		ctx.Flash.Success(ctx.Tr("settings.delete_token_success"))
	}

	ctx.JSONRedirect("")
}

// RegenerateAccessToken response for regenerating a user's access token
func RegenerateAccessToken(ctx *context.Context) {
	op := webop.StartWebOp(ctx, "web_access_token_regenerate",
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.Int64("token_id", ctx.FormInt64("id")),
	)
	defer op.End()
	if before, err := auth_model.GetAccessTokenByID(ctx, ctx.FormInt64("id"), ctx.Doer.ID); err == nil {
		op.SetWebAttrs(attribute.String("token_scope_before", string(before.Scope)), attribute.String("token_hash_fp_before", shortFingerprint(before.TokenHash)))
	}
	t, err := auth_model.RegenerateAccessToken(ctx, ctx.FormInt64("id"), ctx.Doer.ID)
	if err != nil {
		if errors.Is(err, util.ErrNotExist) {
			op.Outcome("refused_not_found")
		} else {
			op.Fail(err)
		}
		ctx.ServerError("RegenerateAccessToken", err)
		return
	}
	op.SetWebAttrs(attribute.Int64("token_owner_id", t.UID), attribute.String("token_scope_after", string(t.Scope)), attribute.String("token_hash_fp_after", shortFingerprint(t.TokenHash)))
	op.Outcome("regenerated")
	ctx.Flash.Success(ctx.Tr("settings.generate_token_success"))
	ctx.Flash.Info(t.Token)
	ctx.JSONRedirect(setting.AppSubURL + "/user/settings/applications")
}

func loadApplicationsData(ctx *context.Context) {
	ctx.Data["AccessTokens"] = NewAccessTokensPanel(ctx, ctx.Doer, ctx.Link)
	if ctx.Written() {
		return
	}
	ctx.Data["EnableOAuth2"] = setting.OAuth2.Enabled

	if setting.OAuth2.Enabled {
		var err error
		ctx.Data["Applications"], err = db.Find[auth_model.OAuth2Application](ctx, auth_model.FindOAuth2ApplicationsOptions{
			OwnerID: ctx.Doer.ID,
		})
		if err != nil {
			ctx.ServerError("GetOAuth2ApplicationsByUserID", err)
			return
		}
		ctx.Data["Grants"], err = auth_model.GetOAuth2GrantsByUserID(ctx, ctx.Doer.ID)
		if err != nil {
			ctx.ServerError("GetOAuth2GrantsByUserID", err)
			return
		}
	}
}
