// Copyright 2014 The Gogs Authors. All rights reserved.
// Copyright 2018 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package org

import (
	"errors"
	"net/http"

	audit_model "gitea.dev/models/audit"
	"gitea.dev/models/db"
	"gitea.dev/models/organization"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/log"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/templates"
	"gitea.dev/modules/web"
	"gitea.dev/routers/web/webop"
	"gitea.dev/services/audit"
	"gitea.dev/services/context"
	"gitea.dev/services/forms"

	"go.opentelemetry.io/otel/attribute"
)

const (
	// tplCreateOrg template path for create organization
	tplCreateOrg templates.TplName = "org/create"
)

// Create render the page for create organization
func Create(ctx *context.Context) {
	ctx.Data["Title"] = ctx.Tr("new_org")
	if !ctx.Doer.CanCreateOrganization() {
		ctx.ServerError("Not allowed", errors.New(ctx.Locale.TrString("org.form.create_org_not_allowed")))
		return
	}

	ctx.Data["visibility"] = setting.Service.DefaultOrgVisibilityMode
	ctx.Data["repo_admin_change_team_access"] = true

	ctx.HTML(http.StatusOK, tplCreateOrg)
}

// CreatePost response for create organization
func CreatePost(ctx *context.Context) {
	form := *web.GetForm[*forms.CreateOrgForm](ctx)
	ctx.Data["Title"] = ctx.Tr("new_org")
	op := webop.StartWebOp(ctx, "web_org_create",
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin),
		attribute.Bool("actor_allow_create_org", ctx.Doer.AllowCreateOrganization),
		attribute.Bool("org_creation_disabled", setting.Admin.DisableRegularOrgCreation),
		attribute.String("org_visibility_requested", form.Visibility.String()),
	)
	defer op.End()

	if !ctx.Doer.CanCreateOrganization() {
		op.Outcome("refused_not_allowed") // answered 500, so the span fails as well
		ctx.ServerError("Not allowed", errors.New(ctx.Locale.TrString("org.form.create_org_not_allowed")))
		return
	}

	if ctx.HasError() {
		op.Outcome("refused_form_invalid")
		ctx.HTML(http.StatusOK, tplCreateOrg)
		return
	}

	org := &organization.Organization{
		Name:                      form.OrgName,
		IsActive:                  true,
		Type:                      user_model.UserTypeOrganization,
		Visibility:                form.Visibility,
		RepoAdminChangeTeamAccess: form.RepoAdminChangeTeamAccess,
	}

	if err := organization.CreateOrganization(ctx, org, ctx.Doer); err != nil {
		ctx.Data["Err_OrgName"] = true
		var errNameReserved db.ErrNameReserved
		var errNamePatternNotAllowed db.ErrNamePatternNotAllowed
		switch {
		case user_model.IsErrUserAlreadyExist(err):
			op.Outcome("refused_name_taken")
			ctx.RenderWithErrDeprecated(ctx.Tr("form.org_name_been_taken"), tplCreateOrg, &form)
		case errors.As(err, &errNameReserved):
			op.Outcome("refused_name_reserved")
			ctx.RenderWithErrDeprecated(ctx.Tr("org.form.name_reserved", errNameReserved.Name), tplCreateOrg, &form)
		case errors.As(err, &errNamePatternNotAllowed):
			op.Outcome("refused_name_pattern")
			ctx.RenderWithErrDeprecated(ctx.Tr("org.form.name_pattern_not_allowed", errNamePatternNotAllowed.Pattern), tplCreateOrg, &form)
		case organization.IsErrUserNotAllowedCreateOrg(err):
			op.Outcome("refused_not_allowed")
			ctx.RenderWithErrDeprecated(ctx.Tr("org.form.create_org_not_allowed"), tplCreateOrg, &form)
		default:
			op.Fail(err)
			ctx.ServerError("CreateOrganization", err)
		}
		return
	}
	op.SetWebAttrs(attribute.Int64("org_id", org.ID))
	if stored, err := user_model.GetUserByID(ctx, org.ID); err != nil {
		op.Error(err)
	} else {
		op.SetWebAttrs(attribute.String("org_visibility_after", stored.Visibility.String()), attribute.Int64("user_type", int64(stored.Type)))
	}
	if isOwner, err := org.IsOwnedBy(ctx, ctx.Doer.ID); err != nil {
		op.Error(err)
	} else {
		op.SetWebAttrs(attribute.Bool("actor_is_org_owner", isOwner))
	}
	op.Outcome("created")
	audit.Record(ctx, audit_model.OrganizationCreate, org.AsUser())

	log.Trace("Organization created: %s", org.Name)

	ctx.Redirect(org.AsUser().DashboardLink())
}
