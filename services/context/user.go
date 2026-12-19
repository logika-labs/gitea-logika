// Copyright 2022 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package context

import (
	"fmt"
	"net/http"
	"strings"

	user_model "gitea.dev/models/user"
	"gitea.dev/modules/session"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// UserAssignmentWeb returns a middleware to handle context-user assignment for web routes
func UserAssignmentWeb() func(ctx *Context) {
	return func(ctx *Context) {
		errorFn := func(status int, msg string) {
			err := fmt.Errorf("%s", msg)
			if status == http.StatusNotFound {
				ctx.NotFound(err)
			} else {
				ctx.ServerError("UserAssignmentWeb", err)
			}
		}
		ctx.ContextUser = userAssignment(ctx.Base, ctx.Doer, errorFn)
		ctx.Data["ContextUser"] = ctx.ContextUser
	}
}

// UserAssignmentAPI returns a middleware to handle context-user assignment for api routes
func UserAssignmentAPI() func(ctx *APIContext) {
	return func(ctx *APIContext) {
		ctx.ContextUser = userAssignment(ctx.Base, ctx.Doer, ctx.APIError)
	}
}

func userAssignment(ctx *Base, doer *user_model.User, errCb func(int, string)) (contextUser *user_model.User) {
	username := ctx.PathParam("username")
	_, span := tracer.Start(ctx, "user_assignment", trace.WithAttributes(append(actorAttrs(doer),
		attribute.Int("user_name_length", len(username)))...))
	outcome := "failed"
	defer func() {
		if contextUser != nil {
			outcome = "assigned"
			span.SetAttributes(
				attribute.Int64("user_id", contextUser.ID),
				attribute.Int("user_found_name_length", len(contextUser.LowerName)),
				attribute.Bool("user_name_matches_path", strings.EqualFold(contextUser.LowerName, username)),
			)
		}
		endSpanByStatus(span, ctx, outcome)
	}()

	if doer != nil && strings.EqualFold(doer.LowerName, username) {
		contextUser = doer
	} else {
		var err error
		contextUser, err = user_model.GetUserByName(ctx, username)
		if err != nil {
			if user_model.IsErrUserNotExist(err) {
				if redirectUserID, err := user_model.LookupUserRedirect(ctx, username); err == nil {
					outcome = "redirected"
					span.SetAttributes(attribute.Int64("redirect_user_id", redirectUserID))
					RedirectToUser(ctx, doer, username, redirectUserID)
				} else if user_model.IsErrUserRedirectNotExist(err) {
					outcome = "not_found"
					errCb(http.StatusNotFound, err.Error())
				} else {
					span.RecordError(err)
					errCb(http.StatusInternalServerError, fmt.Sprintf("LookupUserRedirect: %v", err))
				}
			} else {
				span.RecordError(err)
				errCb(http.StatusInternalServerError, fmt.Sprintf("GetUserByName: %v", err))
			}
		}
	}
	return contextUser
}

func IsDoerSessionImpersonated(sess session.Store) bool {
	return sess.Get(session.KeyImpersonatorData) != nil
}
