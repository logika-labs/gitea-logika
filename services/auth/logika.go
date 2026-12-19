// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package auth

import (
	"errors"
	"time"

	user_model "gitea.dev/models/user"
	"gitea.dev/modules/util"
	source_db "gitea.dev/services/auth/source/db"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/services/auth")

// a Method can't reach the auth_verify span through req.Context() (that is the request's), so Group.Verify lends it via the data store
const authVerifySpanKey = "_logikaAuthVerifySpan"

func endSpan(span trace.Span, err error) {
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.End()
}

// noteAuth sets attributes on the auth_verify span of the Group.Verify running for this request, if any.
func noteAuth(store DataStore, attrs ...attribute.KeyValue) {
	if store == nil {
		return
	}
	if span, ok := store.GetData()[authVerifySpanKey].(trace.Span); ok {
		span.SetAttributes(attrs...)
	}
}

func userTypeName(u *user_model.User) string {
	switch {
	case u == nil:
		return "none"
	case u.ID == user_model.ActionsUserID:
		return "actions"
	case u.ID == user_model.DeployKeyUserID:
		return "deploy_key"
	case u.ID < 0:
		return "system"
	}
	switch u.Type {
	case user_model.UserTypeIndividual:
		return "individual"
	case user_model.UserTypeOrganization:
		return "organization"
	case user_model.UserTypeBot:
		return "bot"
	case user_model.UserTypeRemoteUser:
		return "remote"
	case user_model.UserTypeUserReserved, user_model.UserTypeOrganizationReserved:
		return "reserved"
	}
	return "unknown"
}

func unixNow() int64 {
	return time.Now().Unix()
}

// clientAuthErrorKind names a refusal of the client's own credentials, "" for a failure of ours.
func clientAuthErrorKind(err error) string {
	if refusal := signInRefusal(err); refusal != "" {
		return refusal
	}
	if _, ok := ErrAsUserAuthMessage(err); ok {
		return "refused_auth_message"
	}
	switch {
	case errors.Is(err, util.ErrNotExist):
		return "refused_not_exist"
	case errors.Is(err, util.ErrInvalidArgument):
		return "refused_invalid_argument"
	case errors.Is(err, util.ErrPermissionDenied):
		return "refused_permission_denied"
	}
	return ""
}

// signInRefusal names why a password sign-in was refused, "" when the error is not the client's.
func signInRefusal(err error) string {
	var pwInvalid source_db.ErrUserPasswordInvalid
	var pwNotSet source_db.ErrUserPasswordNotSet
	switch {
	case errors.As(err, &pwInvalid):
		return "refused_bad_password"
	case errors.As(err, &pwNotSet):
		return "refused_password_not_set"
	case user_model.IsErrUserProhibitLogin(err):
		return "refused_prohibit_login"
	case user_model.IsErrEmailAddressNotExist(err):
		return "refused_no_email"
	case user_model.IsErrUserNotExist(err):
		return "refused_no_user"
	}
	return ""
}
