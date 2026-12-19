// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package admin

import (
	"net/http"

	"gitea.dev/models/db"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/container"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/web"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
)

// ListUserBadges lists all badges belonging to a user
func ListUserBadges(ctx *context.APIContext) {
	// swagger:operation GET /admin/users/{username}/badges admin adminListUserBadges
	// ---
	// summary: List a user's badges
	// produces:
	// - application/json
	// parameters:
	// - name: username
	//   in: path
	//   description: username of the user whose badges are to be listed
	//   type: string
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/BadgeList"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_read", attribute.String("api_operation", "admin.ListUserBadges"))
	defer span.End()

	badges, maxResults, err := user_model.GetUserBadges(ctx, ctx.ContextUser)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	utils.LogListed(ctx, "admin.ListUserBadges", db.ListOptions{}, len(badges), maxResults, attribute.Int64("user_id", ctx.ContextUser.ID))
	ctx.SetTotalCountHeader(maxResults)
	ctx.JSON(http.StatusOK, &badges)
}

// AddUserBadges add badges to a user
func AddUserBadges(ctx *context.APIContext) {
	// swagger:operation POST /admin/users/{username}/badges admin adminAddUserBadges
	// ---
	// summary: Add a badge to a user
	// consumes:
	// - application/json
	// produces:
	// - application/json
	// parameters:
	// - name: username
	//   in: path
	//   description: username of the user to whom a badge is to be added
	//   type: string
	//   required: true
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/UserBadgeOption"
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	span := utils.StartAPISpan(ctx, "api_admin_add_user_badges")
	defer span.End()

	form := web.GetForm[*api.UserBadgeOption](ctx)
	badges := prepareBadgesForReplaceOrAdd(*form)
	span.LogAPIAttrs(attribute.Int64("user_id", ctx.ContextUser.ID), attribute.Int64("badges_requested", int64(len(container.SetOf(form.BadgeSlugs...)))))

	if err := user_model.AddUserBadges(ctx, ctx.ContextUser, badges); err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	logBadgesHeld(ctx, span, form.BadgeSlugs)

	ctx.Status(http.StatusNoContent)
}

// DeleteUserBadges delete a badge from a user
func DeleteUserBadges(ctx *context.APIContext) {
	// swagger:operation DELETE /admin/users/{username}/badges admin adminDeleteUserBadges
	// ---
	// summary: Remove a badge from a user
	// produces:
	// - application/json
	// parameters:
	// - name: username
	//   in: path
	//   description: username of the user whose badge is to be deleted
	//   type: string
	//   required: true
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/UserBadgeOption"
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "422":
	//     "$ref": "#/responses/validationError"
	span := utils.StartAPISpan(ctx, "api_admin_delete_user_badges")
	defer span.End()

	form := web.GetForm[*api.UserBadgeOption](ctx)
	badges := prepareBadgesForReplaceOrAdd(*form)
	span.LogAPIAttrs(attribute.Int64("user_id", ctx.ContextUser.ID), attribute.Int64("badges_requested", int64(len(container.SetOf(form.BadgeSlugs...)))))

	if err := user_model.RemoveUserBadges(ctx, ctx.ContextUser, badges); err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	logBadgesHeld(ctx, span, form.BadgeSlugs)

	ctx.Status(http.StatusNoContent)
}

func prepareBadgesForReplaceOrAdd(form api.UserBadgeOption) []*user_model.Badge {
	badges := make([]*user_model.Badge, len(form.BadgeSlugs))
	for i, badge := range form.BadgeSlugs {
		badges[i] = &user_model.Badge{
			Slug: badge,
		}
	}
	return badges
}

// logBadgesHeld counts, apart from the write, how many of the named badges the user holds afterwards.
func logBadgesHeld(ctx *context.APIContext, span *utils.APISpan, slugs []string) {
	held, _, err := user_model.GetUserBadges(ctx, ctx.ContextUser)
	if err != nil {
		span.Fail(err)
		return
	}
	named := container.SetOf(slugs...)
	count := 0
	for _, b := range held {
		if named.Contains(b.Slug) {
			count++
		}
	}
	span.LogAPIAttrs(attribute.Int64("user_badges_requested_held_after", int64(count)))
}
