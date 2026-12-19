// Copyright 2014 The Gogs Authors. All rights reserved.
// Copyright 2020 The Gitea Authors.
// SPDX-License-Identifier: MIT

package org

import (
	"errors"
	"net/http"

	"gitea.dev/models/organization"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/templates"
	"gitea.dev/modules/util"
	shared_user "gitea.dev/routers/web/shared/user"
	"gitea.dev/routers/web/webop"
	"gitea.dev/services/context"
	org_service "gitea.dev/services/org"

	"go.opentelemetry.io/otel/attribute"
)

const (
	// tplMembers template for organization members page
	tplMembers templates.TplName = "org/member/members"
)

// Members render organization users page
func Members(ctx *context.Context) {
	org := ctx.Org.Organization
	ctx.Data["Title"] = org.FullName
	ctx.Data["PageIsOrgMembers"] = true

	page := max(ctx.FormInt("page"), 1)
	keyword := ctx.FormTrim("q")
	ctx.Data["Keyword"] = keyword

	opts := &organization.FindOrgMembersOpts{
		Doer:    ctx.Doer,
		OrgID:   org.ID,
		Keyword: keyword,
	}

	if ctx.Doer != nil {
		isMember, err := ctx.Org.Organization.IsOrgMember(ctx, ctx.Doer.ID)
		if err != nil {
			ctx.ServerError("IsOrgMember", err)
			return
		}
		opts.IsDoerMember = isMember
	}
	ctx.Data["PublicOnly"] = opts.PublicOnly()

	total, err := organization.CountOrgMembers(ctx, opts)
	if err != nil {
		ctx.ServerError("CountOrgMembers", err)
		return
	}

	if _, err := shared_user.RenderUserOrgHeader(ctx); err != nil {
		ctx.ServerError("RenderUserOrgHeader", err)
		return
	}

	pageSize := setting.UI.MembersPagingNum
	pager := context.NewPagerBuilder(ctx).TotalCount(total).PerPageLimit(pageSize).CurPage(page).Build()
	opts.ListOptions.Page = pager.Paginator.Current()
	opts.ListOptions.PageSize = pageSize
	members, membersIsPublic, err := organization.FindOrgMembers(ctx, opts)
	if err != nil {
		ctx.ServerError("GetMembers", err)
		return
	}
	ctx.Data["Page"] = pager
	ctx.Data["Members"] = members
	ctx.Data["MembersIsPublicMember"] = membersIsPublic
	ctx.Data["MembersIsUserOrgOwner"] = organization.IsUserOrgOwner(ctx, members, org.ID)
	ctx.Data["MembersTwoFaStatus"] = members.GetTwoFaStatus(ctx)

	ctx.HTML(http.StatusOK, tplMembers)
}

// MembersAction response for operation to a member of organization
func MembersAction(ctx *context.Context) {
	op := webop.StartWebOp(ctx, "web_org_write",
		attribute.String("org_action", "member_"+ctx.PathParam("action")),
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin),
		attribute.Bool("actor_is_org_owner", ctx.Org.IsOwner),
		attribute.Int64("org_id", ctx.Org.Organization.ID),
		attribute.Int64("user_id", ctx.FormInt64("uid")),
	)
	defer op.End()
	member, err := user_model.GetUserByID(ctx, ctx.FormInt64("uid"))
	if errors.Is(err, util.ErrNotExist) {
		op.Outcome("refused_not_found")
		ctx.HTTPError(http.StatusNotFound)
		return
	} else if err != nil {
		op.Fail(err)
		ctx.ServerError("GetUserByID", err)
		return
	}

	org := ctx.Org.Organization

	switch ctx.PathParam("action") {
	case "private":
		if ctx.Doer.ID != member.ID && !ctx.Org.IsOwner {
			op.Outcome("refused_not_owner")
			ctx.HTTPError(http.StatusNotFound)
			return
		}
		err = organization.ChangeOrgUserStatus(ctx, org.ID, member.ID, false)
	case "public":
		if ctx.Doer.ID != member.ID && !ctx.Org.IsOwner {
			op.Outcome("refused_not_owner")
			ctx.HTTPError(http.StatusNotFound)
			return
		}
		err = organization.ChangeOrgUserStatus(ctx, org.ID, member.ID, true)
	case "remove":
		if !ctx.Org.IsOwner {
			op.Outcome("refused_not_owner")
			ctx.HTTPError(http.StatusNotFound)
			return
		}
		err = org_service.RemoveOrgUser(ctx, org, member)
	case "leave":
		op.SetWebAttrs(attribute.Int64("user_id", ctx.Doer.ID))
		err = org_service.RemoveOrgUser(ctx, org, ctx.Doer)
		if err == nil {
			orgMemberAfter(ctx, op, org.ID, ctx.Doer.ID)
			op.Outcome("done")
			ctx.Flash.Success(ctx.Tr("form.organization_leave_success", org.DisplayName()))
			ctx.JSONRedirect(setting.AppSubURL + "/")
			return
		}
	}

	if err == nil {
		if !op.HasOutcome() {
			orgMemberAfter(ctx, op, org.ID, member.ID)
			op.Outcome("done")
		}
		ctx.JSONOK()
		return
	}

	if organization.IsErrLastOrgOwner(err) {
		op.Outcome("refused_last_owner")
		ctx.JSONError(ctx.Tr("form.last_org_owner"))
		return
	}

	op.Fail(err)
	ctx.JSONErrorAuto(err)
}

func orgMemberAfter(ctx *context.Context, op *webop.Op, orgID, uid int64) {
	isMember, err := organization.IsOrganizationMember(ctx, orgID, uid)
	if err != nil {
		op.Error(err)
		return
	}
	isPublic, err := organization.IsPublicMembership(ctx, orgID, uid)
	if err != nil {
		op.Error(err)
		return
	}
	op.SetWebAttrs(attribute.Bool("org_member_after", isMember), attribute.Bool("org_membership_public_after", isPublic))
}
