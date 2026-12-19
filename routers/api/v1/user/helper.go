// Copyright 2021 The Gitea Authors.
// SPDX-License-Identifier: MIT

package user

import (
	"strings"

	user_model "gitea.dev/models/user"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
)

// GetUserByPathParam get user by the path param name
// it will redirect to the user's new name if the user's name has been changed
func GetUserByPathParam(ctx *context.APIContext, name string) *user_model.User {
	username := ctx.PathParam(name)
	user, err := user_model.GetUserByName(ctx, username)
	if err != nil {
		if user_model.IsErrUserNotExist(err) {
			if redirectUserID, err2 := user_model.LookupUserRedirect(ctx, username); err2 == nil {
				utils.LogAPIDecision(ctx, "api_user_lookup", "redirected", attribute.String("user_lookup_param", name), attribute.Int64("user_redirect_id", redirectUserID))
				context.RedirectToUser(ctx.Base, ctx.Doer, username, redirectUserID)
			} else if user_model.IsErrUserRedirectNotExist(err2) {
				utils.LogAPIDecision(ctx, "api_user_lookup", "refused_not_found", attribute.String("user_lookup_param", name))
				ctx.APIErrorNotFound()
			} else {
				utils.LogAPIDecisionError(ctx, "api_user_lookup", err2, attribute.String("user_lookup_param", name)) // a failed redirect lookup is answered 404
				ctx.APIErrorNotFound()
			}
		} else {
			utils.LogAPIDecisionError(ctx, "api_user_lookup", err, attribute.String("user_lookup_param", name))
			ctx.APIErrorInternal(err)
		}
		return nil
	}
	utils.LogAPIDecision(ctx, "api_user_lookup", "found", attribute.String("user_lookup_param", name), attribute.Int64("user_id", user.ID),
		attribute.Bool("user_name_matches", strings.EqualFold(user.Name, username)))
	return user
}

// GetContextUserByPathParam returns user whose name is presented in URL (path param "username").
func GetContextUserByPathParam(ctx *context.APIContext) *user_model.User {
	return GetUserByPathParam(ctx, "username")
}
