// Copyright 2022 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package common

import (
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/log"
	"gitea.dev/modules/session"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/web/middleware"
	auth_service "gitea.dev/services/auth"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

type AuthResult struct {
	Doer        *user_model.User
	IsBasicAuth bool
}

func AuthShared(ctx *context.Base, sessionStore auth_service.SessionStore, authMethod auth_service.Method) (ar AuthResult, err error) {
	_, span := tracer.Start(ctx, "request_auth", trace.WithAttributes(attribute.Bool("auth_has_session", sessionStore != nil)))
	outcome := "anonymous"
	defer func() {
		authedMethod, _ := ctx.Data["AuthedMethod"].(string)
		span.SetAttributes(attribute.String("auth_method", authedMethod), attribute.String("outcome", outcome))
		span.End()
	}()
	ar.Doer, err = authMethod.Verify(ctx.Req, ctx.Resp, ctx, sessionStore)
	if err != nil {
		_, isUserMessage := auth_service.ErrAsUserAuthMessage(err)
		span.SetAttributes(attribute.Bool("auth_error_is_user_message", isUserMessage))
		outcome = "refused_credentials"
		return ar, err
	}
	if ar.Doer != nil {
		outcome = "signed_in"
		span.SetAttributes(attribute.Int64("actor_id", ar.Doer.ID), attribute.Bool("actor_is_admin", ar.Doer.IsAdmin), attribute.Bool("actor_is_active", ar.Doer.IsActive), attribute.Bool("actor_prohibit_login", ar.Doer.ProhibitLogin))
		if ctx.Locale.Language() != ar.Doer.Language {
			ctx.Locale = middleware.Locale(ctx.Resp, ctx.Req)
		}
		ar.IsBasicAuth = ctx.Data["AuthedMethod"] == auth_service.BasicMethodName

		ctx.Data["IsSigned"] = true
		ctx.Data[middleware.ContextDataKeySignedUser] = ar.Doer
		ctx.Data["SignedUserID"] = ar.Doer.ID
		ctx.Data["IsAdmin"] = ar.Doer.IsAdmin

		if sessionStore != nil {
			if uid := auth_service.ImpersonatorUserID(sessionStore); uid != 0 {
				span.SetAttributes(attribute.Int64("impersonator_id", uid))
				impersonator, err := user_model.GetUserByID(ctx, uid)
				if err != nil {
					span.RecordError(err)
					// the session stays usable, but audit events must not silently lose the admin behind it
					log.Error("Unable to resolve impersonator %d: %v", uid, err)
				} else {
					ctx.Data[middleware.ContextDataKeyImpersonator] = impersonator
				}
			}
		}
	} else {
		ctx.Data["SignedUserID"] = int64(0)
	}
	return ar, nil
}

// VerifyOptions contains required or check options
type VerifyOptions struct {
	SignInRequired               bool
	SignOutRequired              bool
	AdminRequired                bool
	DisableCrossOriginProtection bool
}

func CheckSignedInUser(doer *user_model.User, sess session.Store) (ret struct {
	NeedActivateAccount bool
	LoginIsProhibited   bool
	NeedChangePassword  bool
},
) {
	ret.NeedActivateAccount = !doer.IsActive && setting.Service.RegisterEmailConfirm
	ret.LoginIsProhibited = !doer.IsActive || doer.ProhibitLogin
	isImpersonated := sess != nil && context.IsDoerSessionImpersonated(sess)
	ret.NeedChangePassword = doer.MustChangePassword && !isImpersonated && !doer.IsTypeBot()
	return ret
}
