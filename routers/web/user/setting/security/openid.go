// Copyright 2018 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package security

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	audit_model "gitea.dev/models/audit"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/auth/openid"
	"gitea.dev/modules/base"
	"gitea.dev/modules/log"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/util"
	"gitea.dev/modules/web"
	"gitea.dev/routers/web/webop"
	"gitea.dev/services/audit"
	"gitea.dev/services/context"
	"gitea.dev/services/forms"

	"go.opentelemetry.io/otel/attribute"
)

const openIDAssociationCodeMinutes = 10

// OpenIDPost response for change user's openid
func OpenIDPost(ctx *context.Context) {
	op := webop.StartWebOp(ctx, "web_settings_openid", attribute.String("openid_action", "associate_start"), attribute.Int64("actor_id", ctx.Doer.ID), attribute.Bool("credentials_management_disabled", user_model.IsFeatureDisabledWithLoginType(ctx.Doer, setting.UserFeatureManageCredentials)))
	defer op.End()
	if user_model.IsFeatureDisabledWithLoginType(ctx.Doer, setting.UserFeatureManageCredentials) {
		op.Outcome("refused_feature_disabled")
		ctx.HTTPError(http.StatusNotFound)
		return
	}

	form := web.GetForm[*forms.AddOpenIDForm](ctx)
	ctx.Data["Title"] = ctx.Tr("settings_title")
	ctx.Data["PageIsSettingsSecurity"] = true

	if ctx.HasError() {
		op.Outcome("refused_form_invalid")
		loadSecurityData(ctx, nil)

		ctx.HTML(http.StatusOK, tplSettingsSecurity)
		return
	}

	// WARNING: specifying a wrong OpenID here could lock
	// a user out of her account, would be better to
	// verify/confirm the new OpenID before storing it

	// Also, consider allowing for multiple OpenID URIs

	id, err := openid.Normalize(form.Openid)
	if err != nil {
		op.Outcome("refused_invalid_uri")
		loadSecurityData(ctx, nil)

		ctx.RenderWithErrDeprecated(err.Error(), tplSettingsSecurity, &form)
		return
	}
	form.Openid = id
	log.Trace("Normalized id: " + id)

	oids, err := user_model.GetUserOpenIDs(ctx, ctx.Doer.ID)
	if err != nil {
		op.Fail(err)
		ctx.ServerError("GetUserOpenIDs", err)
		return
	}
	ctx.Data["OpenIDs"] = oids

	// Check that the OpenID is not already used
	for _, obj := range oids {
		if obj.URI == id {
			op.Outcome("refused_openid_taken")
			loadSecurityData(ctx, nil)

			ctx.RenderWithErrDeprecated(ctx.Tr("form.openid_been_used", id), tplSettingsSecurity, &form)
			return
		}
	}

	state := base.CreateTimeLimitCode(fmt.Sprintf("openid_association:%d", ctx.Doer.ID), openIDAssociationCodeMinutes, time.Now(), nil)
	redirectTo := setting.AppURL + "user/settings/security?state=" + state
	url, err := openid.RedirectURL(id, redirectTo, setting.AppURL)
	if err != nil {
		op.Error(err) // discovery of the user's provider failed: theirs or the network's, shown as a refusal
		op.Outcome("refused_provider_discovery_failed")
		loadSecurityData(ctx, nil)

		ctx.RenderWithErrDeprecated(err.Error(), tplSettingsSecurity, &form)
		return
	}
	op.Outcome("redirected_to_provider")
	ctx.Redirect(url)
}

func settingsOpenIDVerify(ctx *context.Context) {
	stateValid := base.VerifyTimeLimitCode(time.Now(), fmt.Sprintf("openid_association:%d", ctx.Doer.ID), openIDAssociationCodeMinutes, ctx.FormString("state"))
	op := webop.StartWebOp(ctx, "web_settings_openid",
		attribute.String("openid_action", "associate_finish"),
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.Bool("association_state_valid", stateValid),
	)
	defer op.End()
	if !stateValid {
		op.Outcome("refused_invalid_state")
		ctx.HTTPError(http.StatusForbidden)
		return
	}

	log.Trace("Incoming call to: " + ctx.Req.URL.String())

	fullURL := setting.AppURL + ctx.Req.URL.String()[1:]
	log.Trace("Full URL: " + fullURL)

	id, err := openid.Verify(fullURL)
	if err != nil {
		op.Outcome("refused_verification_failed")
		ctx.RenderWithErrDeprecated(err.Error(), tplSettingsSecurity, &forms.AddOpenIDForm{
			Openid: id,
		})
		return
	}

	log.Trace("Verified ID: " + id)

	oid := &user_model.UserOpenID{UID: ctx.Doer.ID, URI: id}
	if err = user_model.AddUserOpenID(ctx, oid); err != nil {
		if user_model.IsErrOpenIDAlreadyUsed(err) {
			op.Outcome("refused_openid_taken")
			ctx.RenderWithErrDeprecated(ctx.Tr("form.openid_been_used", id), tplSettingsSecurity, &forms.AddOpenIDForm{Openid: id})
			return
		}
		op.Fail(err)
		ctx.ServerError("AddUserOpenID", err)
		return
	}
	op.SetWebAttrs(attribute.Int64("openid_user_id", oid.UID))
	op.Outcome("done")
	log.Trace("Associated OpenID %s to user %s", id, ctx.Doer.Name)

	audit.Record(ctx, audit_model.UserOpenIDAdd, ctx.Doer, "openid", oid.URI)

	ctx.Flash.Success(ctx.Tr("settings.add_openid_success"))

	ctx.Redirect(setting.AppSubURL + "/user/settings/security")
}

// DeleteOpenID response for delete user's openid
func DeleteOpenID(ctx *context.Context) {
	op := webop.StartWebOp(ctx, "web_settings_openid", attribute.String("openid_action", "delete"), attribute.Int64("actor_id", ctx.Doer.ID), attribute.Bool("credentials_management_disabled", user_model.IsFeatureDisabledWithLoginType(ctx.Doer, setting.UserFeatureManageCredentials)))
	defer op.End()
	if user_model.IsFeatureDisabledWithLoginType(ctx.Doer, setting.UserFeatureManageCredentials) {
		op.Outcome("refused_feature_disabled")
		ctx.HTTPError(http.StatusNotFound)
		return
	}

	oid, err := user_model.GetUserOpenIDByID(ctx, ctx.FormInt64("id"), ctx.Doer.ID)
	if err != nil {
		if errors.Is(err, util.ErrNotExist) {
			op.Outcome("refused_not_found")
			ctx.HTTPError(http.StatusNotFound)
		} else {
			op.Fail(err)
			ctx.ServerError("GetUserOpenIDByID", err)
		}
		return
	}
	op.SetWebAttrs(attribute.Int64("openid_user_id", oid.UID))

	if err := user_model.DeleteUserOpenID(ctx, oid); err != nil {
		if errors.Is(err, util.ErrNotExist) {
			op.Outcome("refused_not_found")
			ctx.HTTPError(http.StatusNotFound)
		} else {
			op.Fail(err)
			ctx.ServerError("DeleteUserOpenID", err)
		}
		return
	}
	op.Outcome("done")

	audit.Record(ctx, audit_model.UserOpenIDRemove, ctx.Doer, "openid", oid.URI)

	log.Trace("OpenID address deleted: %s", ctx.Doer.Name)

	ctx.Flash.Success(ctx.Tr("settings.openid_deletion_success"))
	ctx.JSONRedirect(setting.AppSubURL + "/user/settings/security")
}

// ToggleOpenIDVisibility response for toggle visibility of user's openid
func ToggleOpenIDVisibility(ctx *context.Context) {
	op := webop.StartWebOp(ctx, "web_settings_openid", attribute.String("openid_action", "toggle_visibility"), attribute.Int64("actor_id", ctx.Doer.ID), attribute.Bool("credentials_management_disabled", user_model.IsFeatureDisabledWithLoginType(ctx.Doer, setting.UserFeatureManageCredentials)))
	defer op.End()
	if user_model.IsFeatureDisabledWithLoginType(ctx.Doer, setting.UserFeatureManageCredentials) {
		op.Outcome("refused_feature_disabled")
		ctx.HTTPError(http.StatusNotFound)
		return
	}

	if err := user_model.ToggleUserOpenIDVisibility(ctx, ctx.FormInt64("id"), ctx.Doer); err != nil {
		if errors.Is(err, util.ErrNotExist) {
			op.Outcome("refused_not_found")
			ctx.HTTPError(http.StatusNotFound)
		} else {
			op.Fail(err)
			ctx.ServerError("ToggleUserOpenIDVisibility", err)
		}
		return
	}
	op.Outcome("done")

	ctx.Redirect(setting.AppSubURL + "/user/settings/security")
}
