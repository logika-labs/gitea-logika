// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package user

import (
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/models/user")

func endSpan(span trace.Span, err error) {
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.End()
}

// userFlagAttrs are the account flags a rule compares around a write, under the given suffix.
func userFlagAttrs(u *User, suffix string) []attribute.KeyValue {
	return []attribute.KeyValue{
		attribute.Bool("user_is_admin_"+suffix, u.IsAdmin),
		attribute.Bool("user_is_active_"+suffix, u.IsActive),
		attribute.Bool("user_is_restricted_"+suffix, u.IsRestricted),
		attribute.Bool("user_prohibit_login_"+suffix, u.ProhibitLogin),
		attribute.Bool("user_must_change_password_"+suffix, u.MustChangePassword),
		attribute.String("user_visibility_"+suffix, u.Visibility.String()),
	}
}
