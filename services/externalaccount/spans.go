// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package externalaccount

import (
	"context"
	"errors"

	"gitea.dev/models/db"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/logika"
	"gitea.dev/modules/util"

	"github.com/markbates/goth"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// LinkAccountToUser links an external login to a local user.
func LinkAccountToUser(ctx context.Context, authSourceID int64, user *user_model.User, gothUser goth.User) (err error) {
	ctx, span := logika.Tracer.Start(ctx, "external_account_link", trace.WithAttributes(
		attribute.Int64("subject_user_id", user.ID),
		attribute.Int64("auth_source_id", authSourceID),
		attribute.String("external_provider", gothUser.Provider),
		attribute.Int("external_id_length", len(gothUser.UserID)),
	))
	defer func() {
		outcome := "linked"
		switch {
		case err == nil:
			linked := &user_model.ExternalLoginUser{}
			if has, getErr := db.GetEngine(ctx).Where("external_id = ? AND login_source_id = ?", gothUser.UserID, authSourceID).Get(linked); getErr == nil && has {
				span.SetAttributes(attribute.Int64("external_login_user_id_after", linked.UserID))
			}
		case errors.As(err, new(user_model.ErrExternalLoginUserAlreadyExist)), errors.Is(err, util.ErrAlreadyExist):
			outcome = "refused_exists"
		case errors.Is(err, util.ErrPermissionDenied), errors.Is(err, util.ErrInvalidArgument):
			outcome = "refused_invalid"
		default:
			outcome = "error"
			logika.Fail(span, err)
		}
		span.SetAttributes(attribute.String("outcome", outcome))
		span.End()
	}()
	return linkAccountToUser(ctx, authSourceID, user, gothUser)
}
