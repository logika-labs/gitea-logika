// Copyright 2017 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package org

import (
	"net/http"
	"net/url"

	"gitea.dev/models/db"
	"gitea.dev/models/organization"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/setting"
	api "gitea.dev/modules/structs"
	"gitea.dev/routers/api/v1/user"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/context"
	"gitea.dev/services/convert"
	org_service "gitea.dev/services/org"

	"go.opentelemetry.io/otel/attribute"
)

// listMembers list an organization's members
func listMembers(ctx *context.APIContext, isMember bool) {
	var doerID int64
	if ctx.Doer != nil {
		doerID = ctx.Doer.ID
	}
	span := utils.StartAction(ctx, "api_org_member_list",
		attribute.Int64("org_id", ctx.Org.Organization.ID),
		attribute.Int64("user_id", doerID),
		attribute.Bool("doer_is_site_admin", ctx.IsUserSiteAdmin()),
		attribute.Bool("doer_is_org_member", isMember))
	defer utils.EndAction(ctx, span)
	listOptions := utils.GetListOptions(ctx)
	opts := &organization.FindOrgMembersOpts{
		Doer:         ctx.Doer,
		IsDoerMember: isMember,
		OrgID:        ctx.Org.Organization.ID,
		ListOptions:  listOptions,
	}

	count, err := organization.CountOrgMembers(ctx, opts)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	members, _, err := organization.FindOrgMembers(ctx, opts)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	apiMembers := make([]*api.User, len(members))
	memberIDs := make([]int64, len(members))
	for i, member := range members {
		apiMembers[i] = convert.ToUser(ctx, member, ctx.Doer)
		memberIDs[i] = member.ID
	}
	var rows []*organization.OrgUser
	if err := db.GetEngine(ctx).Where("org_id = ?", ctx.Org.Organization.ID).In("uid", memberIDs).Find(&rows); err == nil {
		private := 0
		for _, row := range rows {
			if !row.IsPublic {
				private++
			}
		}
		span.SetAttributes(attribute.Int("members_listed_not_in_org", len(memberIDs)-len(rows)),
			attribute.Int("members_listed_with_private_membership", private))
	}
	span.SetAttributes(attribute.Int("members_listed", len(members)), attribute.Int64("members_total", count))

	ctx.SetLinkHeader(count, listOptions.PageSize)
	ctx.SetTotalCountHeader(count)
	ctx.JSON(http.StatusOK, apiMembers)
}

// ListMembers list an organization's members
func ListMembers(ctx *context.APIContext) {
	// swagger:operation GET /orgs/{org}/members organization orgListMembers
	// ---
	// summary: List an organization's members
	// produces:
	// - application/json
	// parameters:
	// - name: org
	//   in: path
	//   description: name of the organization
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
	//     "$ref": "#/responses/UserList"
	//   "404":
	//     "$ref": "#/responses/notFound"

	var (
		isMember bool
		err      error
	)

	if ctx.Doer != nil {
		isMember, err = ctx.Org.Organization.IsOrgMember(ctx, ctx.Doer.ID)
		if err != nil {
			ctx.APIErrorInternal(err)
			return
		}
	}
	listMembers(ctx, isMember)
}

// ListPublicMembers list an organization's public members
func ListPublicMembers(ctx *context.APIContext) {
	// swagger:operation GET /orgs/{org}/public_members organization orgListPublicMembers
	// ---
	// summary: List an organization's public members
	// parameters:
	// - name: org
	//   in: path
	//   description: name of the organization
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
	// produces:
	// - application/json
	// responses:
	//   "200":
	//     "$ref": "#/responses/UserList"
	//   "404":
	//     "$ref": "#/responses/notFound"

	listMembers(ctx, false)
}

// IsMember check if a user is a member of an organization
func IsMember(ctx *context.APIContext) {
	var doerID int64
	if ctx.Doer != nil {
		doerID = ctx.Doer.ID
	}
	span := utils.StartAction(ctx, "api_org_membership_check",
		attribute.Int64("org_id", ctx.Org.Organization.ID),
		attribute.Int64("user_id", doerID),
		attribute.Bool("doer_is_site_admin", ctx.IsUserSiteAdmin()))
	defer utils.EndAction(ctx, span)
	// swagger:operation GET /orgs/{org}/members/{username} organization orgIsMember
	// ---
	// summary: Check if a user is a member of an organization
	// parameters:
	// - name: org
	//   in: path
	//   description: name of the organization
	//   type: string
	//   required: true
	// - name: username
	//   in: path
	//   description: username of the user to check for an organization membership
	//   type: string
	//   required: true
	// responses:
	//   "204":
	//     description: user is a member
	//   "303":
	//     description: redirection to /orgs/{org}/public_members/{username}
	//   "404":
	//     description: user is not a member

	userToCheck := user.GetContextUserByPathParam(ctx)
	if ctx.Written() {
		return
	}
	span.SetAttributes(attribute.Int64("member_user_id", userToCheck.ID))
	if ctx.Doer != nil {
		userIsMember, err := ctx.Org.Organization.IsOrgMember(ctx, ctx.Doer.ID)
		span.SetAttributes(attribute.Bool("doer_is_org_member", userIsMember))
		if err != nil {
			ctx.APIErrorInternal(err)
			return
		} else if userIsMember || ctx.Doer.IsAdmin {
			userToCheckIsMember, err := ctx.Org.Organization.IsOrgMember(ctx, userToCheck.ID)
			span.SetAttributes(attribute.Bool("member_is_org_member", userToCheckIsMember))
			if err != nil {
				ctx.APIErrorInternal(err)
			} else if userToCheckIsMember {
				ctx.Status(http.StatusNoContent)
			} else {
				ctx.APIErrorNotFound()
			}
			return
		} else if ctx.Doer.ID == userToCheck.ID {
			ctx.APIErrorNotFound()
			return
		}
	}

	redirectURL := setting.AppSubURL + "/api/v1/orgs/" + url.PathEscape(ctx.Org.Organization.Name) + "/public_members/" + url.PathEscape(userToCheck.Name)
	ctx.Redirect(redirectURL)
}

// IsPublicMember check if a user is a public member of an organization
func IsPublicMember(ctx *context.APIContext) {
	// swagger:operation GET /orgs/{org}/public_members/{username} organization orgIsPublicMember
	// ---
	// summary: Check if a user is a public member of an organization
	// parameters:
	// - name: org
	//   in: path
	//   description: name of the organization
	//   type: string
	//   required: true
	// - name: username
	//   in: path
	//   description: username of the user to check for a public organization membership
	//   type: string
	//   required: true
	// responses:
	//   "204":
	//     description: user is a public member
	//   "404":
	//     description: user is not a public member

	userToCheck := user.GetContextUserByPathParam(ctx)
	if ctx.Written() {
		return
	}
	is, err := organization.IsPublicMembership(ctx, ctx.Org.Organization.ID, userToCheck.ID)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	if is {
		ctx.Status(http.StatusNoContent)
	} else {
		ctx.APIErrorNotFound()
	}
}

func checkCanChangeOrgUserStatus(ctx *context.APIContext, targetUser *user_model.User) {
	span := utils.StartAction(ctx, "api_org_member_status_gate",
		attribute.Int64("org_id", ctx.Org.Organization.ID),
		attribute.Int64("user_id", ctx.Doer.ID),
		attribute.Int64("member_user_id", targetUser.ID),
		attribute.Bool("doer_is_site_admin", ctx.Doer.IsAdmin))
	defer utils.EndAction(ctx, span)
	// allow user themselves to change their status, and allow admins to change any user
	if targetUser.ID == ctx.Doer.ID || ctx.Doer.IsAdmin {
		return
	}
	// allow org owners to change status of members
	isOwner, err := ctx.Org.Organization.IsOwnedBy(ctx, ctx.Doer.ID)
	span.SetAttributes(attribute.Bool("doer_is_org_owner", isOwner))
	if err != nil {
		ctx.APIErrorInternal(err)
	} else if !isOwner {
		ctx.APIError(http.StatusForbidden, "Cannot change member visibility")
	}
}

// PublicizeMember make a member's membership public
func PublicizeMember(ctx *context.APIContext) {
	// swagger:operation PUT /orgs/{org}/public_members/{username} organization orgPublicizeMember
	// ---
	// summary: Publicize a user's membership
	// produces:
	// - application/json
	// parameters:
	// - name: org
	//   in: path
	//   description: name of the organization
	//   type: string
	//   required: true
	// - name: username
	//   in: path
	//   description: username of the user whose membership is to be publicized
	//   type: string
	//   required: true
	// responses:
	//   "204":
	//     description: membership publicized
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"

	userToPublicize := user.GetContextUserByPathParam(ctx)
	if ctx.Written() {
		return
	}
	checkCanChangeOrgUserStatus(ctx, userToPublicize)
	if ctx.Written() {
		return
	}
	span := utils.StartAction(ctx, "api_org_member_visibility_change",
		attribute.Int64("org_id", ctx.Org.Organization.ID),
		attribute.Int64("user_id", ctx.Doer.ID),
		attribute.Int64("member_user_id", userToPublicize.ID),
		attribute.Bool("member_public_requested", true))
	defer utils.EndAction(ctx, span)
	wasMember, _ := organization.IsOrganizationMember(ctx, ctx.Org.Organization.ID, userToPublicize.ID)
	span.SetAttributes(attribute.Bool("member_in_org_before", wasMember))
	err := organization.ChangeOrgUserStatus(ctx, ctx.Org.Organization.ID, userToPublicize.ID, true)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	isPublic, _ := organization.IsPublicMembership(ctx, ctx.Org.Organization.ID, userToPublicize.ID)
	span.SetAttributes(attribute.Bool("member_public_after", isPublic))
	ctx.Status(http.StatusNoContent)
}

// ConcealMember make a member's membership not public
func ConcealMember(ctx *context.APIContext) {
	// swagger:operation DELETE /orgs/{org}/public_members/{username} organization orgConcealMember
	// ---
	// summary: Conceal a user's membership
	// produces:
	// - application/json
	// parameters:
	// - name: org
	//   in: path
	//   description: name of the organization
	//   type: string
	//   required: true
	// - name: username
	//   in: path
	//   description: username of the user whose membership is to be concealed
	//   type: string
	//   required: true
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"

	userToConceal := user.GetContextUserByPathParam(ctx)
	if ctx.Written() {
		return
	}
	checkCanChangeOrgUserStatus(ctx, userToConceal)
	if ctx.Written() {
		return
	}
	span := utils.StartAction(ctx, "api_org_member_visibility_change",
		attribute.Int64("org_id", ctx.Org.Organization.ID),
		attribute.Int64("user_id", ctx.Doer.ID),
		attribute.Int64("member_user_id", userToConceal.ID),
		attribute.Bool("member_public_requested", false))
	defer utils.EndAction(ctx, span)
	wasMember, _ := organization.IsOrganizationMember(ctx, ctx.Org.Organization.ID, userToConceal.ID)
	span.SetAttributes(attribute.Bool("member_in_org_before", wasMember))
	err := organization.ChangeOrgUserStatus(ctx, ctx.Org.Organization.ID, userToConceal.ID, false)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	isPublic, _ := organization.IsPublicMembership(ctx, ctx.Org.Organization.ID, userToConceal.ID)
	span.SetAttributes(attribute.Bool("member_public_after", isPublic))
	ctx.Status(http.StatusNoContent)
}

// DeleteMember remove a member from an organization
func DeleteMember(ctx *context.APIContext) {
	// swagger:operation DELETE /orgs/{org}/members/{username} organization orgDeleteMember
	// ---
	// summary: Remove a member from an organization
	// produces:
	// - application/json
	// parameters:
	// - name: org
	//   in: path
	//   description: name of the organization
	//   type: string
	//   required: true
	// - name: username
	//   in: path
	//   description: username of the user to remove from the organization
	//   type: string
	//   required: true
	// responses:
	//   "204":
	//     description: member removed
	//   "404":
	//     "$ref": "#/responses/notFound"

	member := user.GetContextUserByPathParam(ctx)
	if ctx.Written() {
		return
	}
	span := utils.StartAction(ctx, "api_org_member_remove",
		attribute.Int64("org_id", ctx.Org.Organization.ID),
		attribute.Int64("user_id", ctx.Doer.ID),
		attribute.Int64("member_user_id", member.ID))
	defer utils.EndAction(ctx, span)
	if err := org_service.RemoveOrgUser(ctx, ctx.Org.Organization, member); err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	stillMember, err := organization.IsOrganizationMember(ctx, ctx.Org.Organization.ID, member.ID)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	span.SetAttributes(attribute.Bool("member_remaining_in_org", stillMember))
	ctx.Status(http.StatusNoContent)
}
