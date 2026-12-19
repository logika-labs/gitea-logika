// Copyright 2014 The Gogs Authors. All rights reserved.
// Copyright 2018 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package security

import (
	"errors"
	"net/http"
	"sort"
	"strconv"

	audit_model "gitea.dev/models/audit"
	auth_model "gitea.dev/models/auth"
	"gitea.dev/models/db"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/optional"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/templates"
	"gitea.dev/modules/util"
	"gitea.dev/routers/web/webop"
	"gitea.dev/services/audit"
	"gitea.dev/services/auth/source/oauth2"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
)

const (
	tplSettingsSecurity    templates.TplName = "user/settings/security/security"
	tplSettingsTwofaEnroll templates.TplName = "user/settings/security/twofa_enroll"
)

// Security render change user's password page and 2FA
func Security(ctx *context.Context) {
	features := user_model.DisabledFeaturesWithLoginType(ctx.Doer).Values()
	sort.Strings(features)
	op := webop.StartWebOp(ctx, "web_settings_page",
		attribute.String("settings_page", "security"),
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.StringSlice("actor_disabled_features", features),
	)
	defer op.End()
	if user_model.IsFeatureDisabledWithLoginType(ctx.Doer,
		setting.UserFeatureManageMFA, setting.UserFeatureManageCredentials) {
		op.Outcome("refused_feature_disabled")
		ctx.HTTPError(http.StatusNotFound)
		return
	}

	ctx.Data["Title"] = ctx.Tr("settings.security")
	ctx.Data["PageIsSettingsSecurity"] = true

	if ctx.FormString("openid.return_to") != "" {
		op.Outcome("openid_return")
		settingsOpenIDVerify(ctx)
		return
	}

	loadSecurityData(ctx, op)
	op.Outcome("shown")

	ctx.HTML(http.StatusOK, tplSettingsSecurity)
}

// DeleteAccountLink delete a single account link
func DeleteAccountLink(ctx *context.Context) {
	op := webop.StartWebOp(ctx, "web_settings_account_link_delete", attribute.Int64("actor_id", ctx.Doer.ID), attribute.Int64("auth_source_id", ctx.FormInt64("id")), attribute.Bool("credentials_management_disabled", user_model.IsFeatureDisabledWithLoginType(ctx.Doer, setting.UserFeatureManageCredentials)))
	defer op.End()
	if user_model.IsFeatureDisabledWithLoginType(ctx.Doer, setting.UserFeatureManageCredentials) {
		op.Outcome("refused_feature_disabled")
		ctx.HTTPError(http.StatusNotFound)
		return
	}

	id := ctx.FormInt64("id")
	if id <= 0 {
		op.Outcome("refused_no_id")
		ctx.Flash.Error("Account link id is not given")
	} else {
		if removed, err := user_model.RemoveAccountLink(ctx, ctx.Doer, id); err != nil {
			if errors.Is(err, util.ErrNotExist) {
				op.Outcome("refused_not_found")
			} else {
				op.Fail(err)
			}
			ctx.Flash.Error("RemoveAccountLink: " + err.Error())
		} else {
			op.SetWebAttrs(attribute.Int64("links_removed", removed))
			op.Outcome("done")
			audit.Record(ctx, audit_model.UserExternalLoginRemove, ctx.Doer, "auth_source_id", id)

			ctx.Flash.Success(ctx.Tr("settings.remove_account_link_success"))
		}
	}

	ctx.JSONRedirect(setting.AppSubURL + "/user/settings/security")
}

// loadSecurityData logs on op, when given, how many account links it found and lists.
func loadSecurityData(ctx *context.Context, op *webop.Op) {
	enrolled, err := auth_model.HasTwoFactorByUID(ctx, ctx.Doer.ID)
	if err != nil {
		ctx.ServerError("SettingsTwoFactor", err)
		return
	}
	ctx.Data["TOTPEnrolled"] = enrolled

	credentials, err := auth_model.GetWebAuthnCredentialsByUID(ctx, ctx.Doer.ID)
	if err != nil {
		ctx.ServerError("GetWebAuthnCredentialsByUID", err)
		return
	}
	ctx.Data["WebAuthnCredentials"] = credentials

	tokens, err := db.Find[auth_model.AccessToken](ctx, auth_model.ListAccessTokensOptions{UserID: ctx.Doer.ID})
	if err != nil {
		ctx.ServerError("ListAccessTokens", err)
		return
	}
	ctx.Data["Tokens"] = tokens

	accountLinks, err := db.Find[user_model.ExternalLoginUser](ctx, user_model.FindExternalUserOptions{
		UserID:  ctx.Doer.ID,
		OrderBy: "login_source_id DESC",
	})
	if err != nil {
		ctx.ServerError("ListAccountLinks", err)
		return
	}

	// map the provider display name with the AuthSource
	sources := make(map[*auth_model.Source]string)
	var linkSourcesMissing int64
	var missingSourceIDs []string
	for _, externalAccount := range accountLinks {
		authSource, err := auth_model.GetSourceByID(ctx, externalAccount.LoginSourceID)
		if err != nil {
			linkSourcesMissing++
			missingSourceIDs = append(missingSourceIDs, strconv.FormatInt(externalAccount.LoginSourceID, 10))
			if !auth_model.IsErrSourceNotExist(err) && op != nil {
				op.Error(err)
			}
		}
		if err == nil {
			var providerDisplayName string

			type DisplayNamed interface {
				DisplayName() string
			}

			type Named interface {
				Name() string
			}

			if displayNamed, ok := authSource.Cfg.(DisplayNamed); ok {
				providerDisplayName = displayNamed.DisplayName()
			} else if named, ok := authSource.Cfg.(Named); ok {
				providerDisplayName = named.Name()
			} else {
				providerDisplayName = authSource.Name
			}
			sources[authSource] = providerDisplayName
		}
	}
	ctx.Data["AccountLinks"] = sources
	if op != nil {
		op.SetWebAttrs(attribute.Int64("account_links_found", int64(len(accountLinks))), attribute.Int64("account_links_listed", int64(len(sources))), attribute.Int64("account_link_sources_missing", linkSourcesMissing), attribute.StringSlice("account_link_missing_source_ids", missingSourceIDs))
	}

	authSources, err := db.Find[auth_model.Source](ctx, auth_model.FindSourcesOptions{
		IsActive:  optional.None[bool](),
		LoginType: auth_model.OAuth2,
	})
	if err != nil {
		ctx.ServerError("FindSources", err)
		return
	}

	var orderedOAuth2Names []string
	oauth2Providers := make(map[string]oauth2.Provider)
	for _, source := range authSources {
		provider, err := oauth2.CreateProviderFromSource(source)
		if err != nil {
			ctx.ServerError("CreateProviderFromSource", err)
			return
		}
		oauth2Providers[source.Name] = provider
		if source.IsActive {
			orderedOAuth2Names = append(orderedOAuth2Names, source.Name)
		}
	}

	sort.Strings(orderedOAuth2Names)
	if op != nil {
		op.SetWebAttrs(attribute.Int64("oauth2_sources_found", int64(len(authSources))), attribute.Int64("oauth2_sources_listed", int64(len(orderedOAuth2Names))))
		if n, err := db.Count[auth_model.Source](ctx, auth_model.FindSourcesOptions{IsActive: optional.Some(true), LoginType: auth_model.OAuth2}); err != nil {
			op.Error(err)
		} else {
			op.SetWebAttrs(attribute.Int64("oauth2_sources_active", n))
		}
	}

	ctx.Data["OrderedOAuth2Names"] = orderedOAuth2Names
	ctx.Data["OAuth2Providers"] = oauth2Providers

	openid, err := user_model.GetUserOpenIDs(ctx, ctx.Doer.ID)
	if err != nil {
		ctx.ServerError("GetUserOpenIDs", err)
		return
	}
	ctx.Data["OpenIDs"] = openid
}
