// Copyright 2015 The Gogs Authors. All rights reserved.
// Copyright 2020 The Gitea Authors.
// SPDX-License-Identifier: MIT

package user

import (
	"net/http"

	user_model "gitea.dev/models/user"
	api "gitea.dev/modules/structs"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/context"
	"gitea.dev/services/convert"

	"go.opentelemetry.io/otel/attribute"
)

func responseAPIUsers(ctx *context.APIContext, users []*user_model.User) {
	apiUsers := make([]*api.User, len(users))
	for i := range users {
		apiUsers[i] = convert.ToUser(ctx, users[i], ctx.Doer)
	}
	ctx.JSON(http.StatusOK, &apiUsers)
}

func listUserFollowers(ctx *context.APIContext, u *user_model.User) {
	listOptions := utils.GetListOptions(ctx)
	users, count, err := user_model.GetUserFollowers(ctx, u, ctx.Doer, listOptions)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	utils.LogCurrentAPIAttrs(ctx, listAttrs(ctx, u.ID, listOptions.PageSize, len(users), count, 0, countHiddenUsers(ctx, users))...)

	ctx.SetLinkHeader(count, listOptions.PageSize)
	ctx.SetTotalCountHeader(count)
	responseAPIUsers(ctx, users)
}

// ListMyFollowers list the authenticated user's followers
func ListMyFollowers(ctx *context.APIContext) {
	// swagger:operation GET /user/followers user userCurrentListFollowers
	// ---
	// summary: List the authenticated user's followers
	// parameters:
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
	span := utils.StartAPISpan(ctx, "api_user_list", attribute.String("api_operation", "user.ListMyFollowers"))
	defer span.End()

	listUserFollowers(ctx, ctx.Doer)
}

// ListFollowers list the given user's followers
func ListFollowers(ctx *context.APIContext) {
	// swagger:operation GET /users/{username}/followers user userListFollowers
	// ---
	// summary: List the given user's followers
	// produces:
	// - application/json
	// parameters:
	// - name: username
	//   in: path
	//   description: username of the user whose followers are to be listed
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
	span := utils.StartAPISpan(ctx, "api_user_list", attribute.String("api_operation", "user.ListFollowers"))
	defer span.End()

	listUserFollowers(ctx, ctx.ContextUser)
}

func listUserFollowing(ctx *context.APIContext, u *user_model.User) {
	listOptions := utils.GetListOptions(ctx)
	users, count, err := user_model.GetUserFollowing(ctx, u, ctx.Doer, listOptions)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	utils.LogCurrentAPIAttrs(ctx, listAttrs(ctx, u.ID, listOptions.PageSize, len(users), count, 0, countHiddenUsers(ctx, users))...)

	ctx.SetLinkHeader(count, listOptions.PageSize)
	ctx.SetTotalCountHeader(count)
	responseAPIUsers(ctx, users)
}

// ListMyFollowing list the users that the authenticated user is following
func ListMyFollowing(ctx *context.APIContext) {
	// swagger:operation GET /user/following user userCurrentListFollowing
	// ---
	// summary: List the users that the authenticated user is following
	// parameters:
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
	span := utils.StartAPISpan(ctx, "api_user_list", attribute.String("api_operation", "user.ListMyFollowing"))
	defer span.End()

	listUserFollowing(ctx, ctx.Doer)
}

// ListFollowing list the users that the given user is following
func ListFollowing(ctx *context.APIContext) {
	// swagger:operation GET /users/{username}/following user userListFollowing
	// ---
	// summary: List the users that the given user is following
	// produces:
	// - application/json
	// parameters:
	// - name: username
	//   in: path
	//   description: username of the user whose followed users are to be listed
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
	span := utils.StartAPISpan(ctx, "api_user_list", attribute.String("api_operation", "user.ListFollowing"))
	defer span.End()

	listUserFollowing(ctx, ctx.ContextUser)
}

func checkUserFollowing(ctx *context.APIContext, u *user_model.User, followID int64) {
	utils.LogCurrentAPIAttrs(ctx, attribute.Int64("follower_id", u.ID), attribute.Int64("user_id", followID))
	if user_model.IsFollowing(ctx, u.ID, followID) {
		ctx.Status(http.StatusNoContent)
	} else {
		ctx.APIErrorNotFound()
	}
}

// CheckMyFollowing whether the given user is followed by the authenticated user
func CheckMyFollowing(ctx *context.APIContext) {
	// swagger:operation GET /user/following/{username} user userCurrentCheckFollowing
	// ---
	// summary: Check whether a user is followed by the authenticated user
	// parameters:
	// - name: username
	//   in: path
	//   description: username of the user to check for authenticated followers
	//   type: string
	//   required: true
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_user_read", attribute.String("api_operation", "user.CheckMyFollowing"))
	defer span.End()

	checkUserFollowing(ctx, ctx.Doer, ctx.ContextUser.ID)
}

// CheckFollowing check if one user is following another user
func CheckFollowing(ctx *context.APIContext) {
	// swagger:operation GET /users/{username}/following/{target} user userCheckFollowing
	// ---
	// summary: Check if one user is following another user
	// parameters:
	// - name: username
	//   in: path
	//   description: username of the following user
	//   type: string
	//   required: true
	// - name: target
	//   in: path
	//   description: username of the followed user
	//   type: string
	//   required: true
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_user_read", attribute.String("api_operation", "user.CheckFollowing"))
	defer span.End()

	target := GetUserByPathParam(ctx, "target") // FIXME: it is not right to call this function, it should load the "target" directly
	if ctx.Written() {
		return
	}
	checkUserFollowing(ctx, ctx.ContextUser, target.ID)
}

func Follow(ctx *context.APIContext) {
	// swagger:operation PUT /user/following/{username} user userCurrentPutFollow
	// ---
	// summary: Follow a user
	// parameters:
	// - name: username
	//   in: path
	//   description: username of the user to follow
	//   type: string
	//   required: true
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_user_follow")
	defer span.End()
	logFollowState(ctx, span, false)
	defer logFollowState(ctx, span, true)

	if err := user_model.FollowUser(ctx, ctx.Doer, ctx.ContextUser); err != nil {
		ctx.APIErrorAuto(err)
		return
	}
	ctx.Status(http.StatusNoContent)
}

func Unfollow(ctx *context.APIContext) {
	// swagger:operation DELETE /user/following/{username} user userCurrentDeleteFollow
	// ---
	// summary: Unfollow a user
	// parameters:
	// - name: username
	//   in: path
	//   description: username of the user to unfollow
	//   type: string
	//   required: true
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_user_unfollow")
	defer span.End()
	span.LogAPIAttrs(attribute.Int64("user_id", ctx.ContextUser.ID))
	defer logFollowState(ctx, span, true)

	if err := user_model.UnfollowUser(ctx, ctx.Doer.ID, ctx.ContextUser.ID); err != nil {
		ctx.APIErrorAuto(err)
		return
	}
	ctx.Status(http.StatusNoContent)
}

// countHiddenUsers counts listed accounts an anonymous viewer could not see: those not public.
func countHiddenUsers(ctx *context.APIContext, users []*user_model.User) int {
	n := 0
	for _, u := range users {
		if u.Visibility != api.VisibleTypePublic && (ctx.Doer == nil || u.ID != ctx.Doer.ID) {
			n++
		}
	}
	return n
}

// logFollowState reads whether the actor follows the user and whether either blocks the other, as stored.
func logFollowState(ctx *context.APIContext, span *utils.APISpan, after bool) {
	following := user_model.IsFollowing(ctx, ctx.Doer.ID, ctx.ContextUser.ID)
	if after {
		span.LogAPIAttrs(attribute.Bool("follow_exists_after", following))
		return
	}
	blocked := user_model.IsUserBlockedBy(ctx, ctx.Doer, ctx.ContextUser.ID) || user_model.IsUserBlockedBy(ctx, ctx.ContextUser, ctx.Doer.ID)
	span.LogAPIAttrs(
		attribute.Int64("user_id", ctx.ContextUser.ID),
		attribute.Int64("user_type", int64(ctx.ContextUser.Type)),
		attribute.Bool("follow_exists_before", following),
		attribute.Bool("block_between_users", blocked),
	)
}
