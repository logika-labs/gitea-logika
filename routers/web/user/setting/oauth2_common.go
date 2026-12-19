// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package setting

import (
	"fmt"
	"net/http"
	"slices"
	"strings"

	"gitea.dev/models/auth"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/templates"
	"gitea.dev/modules/util"
	"gitea.dev/modules/web"
	shared_user "gitea.dev/routers/web/shared/user"
	"gitea.dev/routers/web/webop"
	"gitea.dev/services/audit"
	"gitea.dev/services/context"
	"gitea.dev/services/forms"

	"go.opentelemetry.io/otel/attribute"
)

type OAuth2CommonHandlers struct {
	Owner              *user_model.User  // nil for instance-wide, otherwise the Org or User owning the applications
	BasePathList       string            // the base URL for the application list page, eg: "/user/setting/applications"
	BasePathEditPrefix string            // the base URL for the application edit page, will be appended with app id, eg: "/user/setting/applications/oauth2"
	TplAppEdit         templates.TplName // the template for the application edit page
}

func (oa *OAuth2CommonHandlers) ownerID() int64 {
	if oa.Owner != nil {
		return oa.Owner.ID
	}
	return 0
}

// recordAudit emits an OAuth2 application audit event scoped to the owner, which
// is nil for instance-wide (admin) applications, an organization, or a user.
func (oa *OAuth2CommonHandlers) recordAudit(ctx *context.Context, actions audit.ScopedActions, appName string) {
	audit.RecordScoped(ctx, oa.Owner, nil, actions, "oauth2_application", appName)
}

func (oa *OAuth2CommonHandlers) renderEditPage(ctx *context.Context, app *auth.OAuth2Application) {
	ctx.Data["App"] = app
	ctx.Data["FormActionPath"] = fmt.Sprintf("%s/%d", oa.BasePathEditPrefix, app.ID)

	if ctx.ContextUser != nil && ctx.ContextUser.IsOrganization() {
		if _, err := shared_user.RenderUserOrgHeader(ctx); err != nil {
			ctx.ServerError("RenderUserOrgHeader", err)
			return
		}
	}

	ctx.HTML(http.StatusOK, oa.TplAppEdit)
}

// AddApp adds an oauth2 application
func (oa *OAuth2CommonHandlers) AddApp(ctx *context.Context) {
	op := oa.startOp(ctx, "create")
	defer op.End()
	form := web.GetForm[*forms.EditOAuth2ApplicationForm](ctx)
	op.SetWebAttrs(attribute.Bool("oauth2_app_confidential_requested", form.ConfidentialClient))
	op.SetWebAttrs(redirectURIAttrs(util.SplitTrimSpace(form.RedirectURIs, "\n"))...)
	if ctx.HasError() {
		op.Outcome("refused_form_invalid")
		ctx.Flash.Error(ctx.GetErrMsg())
		// go to the application list page
		ctx.Redirect(oa.BasePathList)
		return
	}

	app, err := auth.CreateOAuth2Application(ctx, auth.CreateOAuth2ApplicationOptions{
		Name:                       form.Name,
		RedirectURIs:               util.SplitTrimSpace(form.RedirectURIs, "\n"),
		UserID:                     oa.ownerID(),
		ConfidentialClient:         form.ConfidentialClient,
		SkipSecondaryAuthorization: form.SkipSecondaryAuthorization,
	})
	if err != nil {
		op.Fail(err)
		ctx.ServerError("CreateOAuth2Application", err)
		return
	}
	op.SetWebAttrs(attribute.Int64("oauth2_app_id", app.ID), attribute.Int64("oauth2_app_owner_id", app.UID), attribute.Bool("oauth2_app_confidential_after", app.ConfidentialClient),
		attribute.Int("oauth2_redirect_uri_count_after", len(app.RedirectURIs)))

	oa.recordAudit(ctx, audit.OAuth2ApplicationAdd, app.Name)

	// render the edit page with secret
	ctx.Flash.Success(ctx.Tr("settings.create_oauth2_application_success"), true)
	ctx.Data["ClientSecret"], err = app.GenerateClientSecret(ctx)
	if err != nil {
		op.Fail(err)
		ctx.ServerError("GenerateClientSecret", err)
		return
	}
	op.Outcome("done")

	oa.renderEditPage(ctx, app)
}

// EditShow displays the given application
func (oa *OAuth2CommonHandlers) EditShow(ctx *context.Context) {
	op := oa.startOp(ctx, "view")
	defer op.End()
	op.SetWebAttrs(attribute.Int64("oauth2_app_id", ctx.PathParamInt64("id")))
	app, err := auth.GetOAuth2ApplicationByID(ctx, ctx.PathParamInt64("id"))
	if err != nil {
		if auth.IsErrOAuthApplicationNotFound(err) {
			op.Outcome("refused_not_found")
			ctx.NotFound(err)
			return
		}
		op.Fail(err)
		ctx.ServerError("GetOAuth2ApplicationByID", err)
		return
	}
	op.SetWebAttrs(attribute.Int64("oauth2_app_owner_id", app.UID))
	if app.UID != oa.ownerID() {
		op.Outcome("refused_not_owned")
		ctx.NotFound(nil)
		return
	}
	op.Outcome("done")
	oa.renderEditPage(ctx, app)
}

// EditSave saves the oauth2 application
func (oa *OAuth2CommonHandlers) EditSave(ctx *context.Context) {
	op := oa.startOp(ctx, "edit")
	defer op.End()
	form := web.GetForm[*forms.EditOAuth2ApplicationForm](ctx)
	op.SetWebAttrs(attribute.Int64("oauth2_app_id", ctx.PathParamInt64("id")), attribute.Bool("oauth2_app_confidential_requested", form.ConfidentialClient))
	op.SetWebAttrs(redirectURIAttrs(util.SplitTrimSpace(form.RedirectURIs, "\n"))...)

	if ctx.HasError() {
		op.Outcome("refused_form_invalid")
		app, err := auth.GetOAuth2ApplicationByID(ctx, ctx.PathParamInt64("id"))
		if err != nil {
			if auth.IsErrOAuthApplicationNotFound(err) {
				ctx.NotFound(err)
				return
			}
			ctx.ServerError("GetOAuth2ApplicationByID", err)
			return
		}
		if app.UID != oa.ownerID() {
			ctx.NotFound(nil)
			return
		}
		oa.renderEditPage(ctx, app)
		return
	}

	updatedApp, err := auth.UpdateOAuth2Application(ctx, auth.UpdateOAuth2ApplicationOptions{
		ID:                         ctx.PathParamInt64("id"),
		Name:                       form.Name,
		RedirectURIs:               util.SplitTrimSpace(form.RedirectURIs, "\n"),
		UserID:                     oa.ownerID(),
		ConfidentialClient:         form.ConfidentialClient,
		SkipSecondaryAuthorization: form.SkipSecondaryAuthorization,
	})
	if err != nil {
		if auth.IsErrOAuthApplicationNotFound(err) {
			op.Outcome("refused_not_owned") // another owner's or a missing app, though ServerError answers it 500
		} else {
			op.Fail(err)
		}
		ctx.ServerError("UpdateOAuth2Application", err)
		return
	}
	op.SetWebAttrs(attribute.Int64("oauth2_app_owner_id", updatedApp.UID), attribute.Bool("oauth2_app_confidential_after", updatedApp.ConfidentialClient),
		attribute.Int("oauth2_redirect_uri_count_after", len(updatedApp.RedirectURIs)))
	op.Outcome("done")

	oa.recordAudit(ctx, audit.OAuth2ApplicationUpdate, updatedApp.Name)

	ctx.Flash.Success(ctx.Tr("settings.update_oauth2_application_success"))
	ctx.Redirect(oa.BasePathList)
}

// RegenerateSecret regenerates the secret
func (oa *OAuth2CommonHandlers) RegenerateSecret(ctx *context.Context) {
	op := oa.startOp(ctx, "regenerate_secret")
	defer op.End()
	op.SetWebAttrs(attribute.Int64("oauth2_app_id", ctx.PathParamInt64("id")))
	app, err := auth.GetOAuth2ApplicationByID(ctx, ctx.PathParamInt64("id"))
	if err != nil {
		if auth.IsErrOAuthApplicationNotFound(err) {
			op.Outcome("refused_not_found")
			ctx.NotFound(err)
			return
		}
		op.Fail(err)
		ctx.ServerError("GetOAuth2ApplicationByID", err)
		return
	}
	op.SetWebAttrs(attribute.Int64("oauth2_app_owner_id", app.UID))
	if app.UID != oa.ownerID() {
		op.Outcome("refused_not_owned")
		ctx.NotFound(nil)
		return
	}
	ctx.Data["ClientSecret"], err = app.GenerateClientSecret(ctx)
	if err != nil {
		op.Fail(err)
		ctx.ServerError("GenerateClientSecret", err)
		return
	}
	op.Outcome("done")

	oa.recordAudit(ctx, audit.OAuth2ApplicationSecret, app.Name)

	ctx.Flash.Success(ctx.Tr("settings.update_oauth2_application_success"), true)
	oa.renderEditPage(ctx, app)
}

// DeleteApp deletes the given oauth2 application
func (oa *OAuth2CommonHandlers) DeleteApp(ctx *context.Context) {
	op := oa.startOp(ctx, "delete")
	defer op.End()
	op.SetWebAttrs(attribute.Int64("oauth2_app_id", ctx.PathParamInt64("id")))
	app, err := auth.GetOAuth2ApplicationByID(ctx, ctx.PathParamInt64("id"))
	if err != nil {
		if auth.IsErrOAuthApplicationNotFound(err) {
			op.Outcome("refused_not_found")
		} else {
			op.Fail(err)
		}
		ctx.NotFoundOrServerError("GetOAuth2ApplicationByID", auth.IsErrOAuthApplicationNotFound, err)
		return
	}
	op.SetWebAttrs(attribute.Int64("oauth2_app_owner_id", app.UID))

	if err := auth.DeleteOAuth2Application(ctx, app.ID, oa.ownerID()); err != nil {
		if auth.IsErrOAuthApplicationNotFound(err) {
			op.Outcome("refused_not_owned") // though ServerError answers it 500
		} else {
			op.Fail(err)
		}
		ctx.ServerError("DeleteOAuth2Application", err)
		return
	}
	op.Outcome("done")

	oa.recordAudit(ctx, audit.OAuth2ApplicationRemove, app.Name)

	ctx.Flash.Success(ctx.Tr("settings.remove_oauth2_application_success"))
	ctx.JSONRedirect(oa.BasePathList)
}

// RevokeGrant revokes the grant
func (oa *OAuth2CommonHandlers) RevokeGrant(ctx *context.Context) {
	op := oa.startOp(ctx, "revoke_grant")
	defer op.End()
	op.SetWebAttrs(attribute.Int64("oauth2_grant_id", ctx.PathParamInt64("grantId")))
	grant, err := auth.GetOAuth2GrantByID(ctx, ctx.PathParamInt64("grantId"))
	if err != nil {
		op.Fail(err)
		ctx.ServerError("GetOAuth2GrantByID", err)
		return
	}
	if grant != nil {
		op.SetWebAttrs(attribute.Int64("oauth2_grant_owner_id", grant.UserID))
	}
	// grants belong to individual users, so this also rejects the instance-wide
	// (owner nil, ID 0) and organization handlers without assuming who routes here
	if grant == nil || oa.Owner == nil || grant.UserID != oa.Owner.ID {
		op.Outcome(util.Iif(grant == nil, "refused_not_found", "refused_not_owned"))
		ctx.NotFound(nil)
		return
	}

	app, err := auth.GetOAuth2ApplicationByID(ctx, grant.ApplicationID)
	if err != nil {
		if auth.IsErrOAuthApplicationNotFound(err) {
			op.Outcome("refused_not_found")
		} else {
			op.Fail(err)
		}
		ctx.NotFoundOrServerError("GetOAuth2ApplicationByID", auth.IsErrOAuthApplicationNotFound, err)
		return
	}

	if err := auth.RevokeOAuth2Grant(ctx, grant.ID, oa.ownerID()); err != nil {
		op.Fail(err)
		ctx.ServerError("RevokeOAuth2Grant", err)
		return
	}
	op.Outcome("done")

	oa.recordAudit(ctx, audit.OAuth2ApplicationRevoke, app.Name)

	ctx.Flash.Success(ctx.Tr("settings.revoke_oauth2_grant_success"))
	ctx.JSONRedirect(oa.BasePathList)
}

func (oa *OAuth2CommonHandlers) startOp(ctx *context.Context, action string) *webop.Op {
	return webop.StartWebOp(ctx, "web_oauth2_app_change",
		attribute.String("oauth2_app_action", action),
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin),
		attribute.Int64("oauth2_handler_owner_id", oa.ownerID()),
		attribute.Bool("oauth2_handler_owner_is_org", oa.Owner != nil && oa.Owner.IsOrganization()),
	)
}

// redirectURIAttrs counts the redirect URIs by scheme, apart from the form's own validation.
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
		attribute.Int("oauth2_redirect_uri_count", len(uris)),
		attribute.Int("oauth2_redirect_uri_non_http_count", nonHTTP),
		attribute.Int("oauth2_redirect_uri_custom_allowed_count", customAllowed),
		attribute.Bool("oauth2_custom_schemes_allowed", len(setting.OAuth2.CustomSchemes) > 0),
	}
}
