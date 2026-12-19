// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package externalaccount

import (
	"context"
	"errors"
	"strconv"
	"strings"

	audit_model "gitea.dev/models/audit"
	"gitea.dev/models/db"
	issues_model "gitea.dev/models/issues"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/structs"
	"gitea.dev/services/audit"

	"github.com/markbates/goth"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/services/externalaccount")

func toExternalLoginUser(authSourceID int64, user *user_model.User, gothUser goth.User) *user_model.ExternalLoginUser {
	return &user_model.ExternalLoginUser{
		ExternalID:        gothUser.UserID,
		UserID:            user.ID,
		LoginSourceID:     authSourceID,
		RawData:           gothUser.RawData,
		Provider:          gothUser.Provider,
		Email:             gothUser.Email,
		Name:              gothUser.Name,
		FirstName:         gothUser.FirstName,
		LastName:          gothUser.LastName,
		NickName:          gothUser.NickName,
		Description:       gothUser.Description,
		AvatarURL:         gothUser.AvatarURL,
		Location:          gothUser.Location,
		AccessToken:       gothUser.AccessToken,
		AccessTokenSecret: gothUser.AccessTokenSecret,
		RefreshToken:      gothUser.RefreshToken,
		ExpiresAt:         gothUser.ExpiresAt,
	}
}

// LinkAccountToUser link the gothUser to the user
func LinkAccountToUser(ctx context.Context, authSourceID int64, user *user_model.User, gothUser goth.User) (err error) {
	externalLoginUser := toExternalLoginUser(authSourceID, user, gothUser)
	ctx, span := tracer.Start(ctx, "external_account_link", trace.WithAttributes(
		attribute.Int64("user_id", user.ID),
		attribute.Int64("auth_source_id", authSourceID),
		attribute.Int64("external_id_length", int64(len(gothUser.UserID))),
	))
	outcome := "failed"
	defer func() {
		if outcome == "linked" || outcome == "refused_already_linked" {
			stored, has, getErr := user_model.GetExternalLogin(ctx, authSourceID, externalLoginUser.ExternalID)
			if getErr == nil {
				linkedTo := int64(0)
				if has {
					linkedTo = stored.UserID
				}
				span.SetAttributes(
					attribute.Bool("external_link_stored", has),
					attribute.Bool("external_link_user_matches", has && stored.UserID == user.ID),
					attribute.Int64("external_login_user_id_after", linkedTo),
				)
			}
		}
		span.SetAttributes(attribute.String("outcome", outcome))
		if err != nil && outcome != "refused_already_linked" {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()

	if err := user_model.LinkExternalToUser(ctx, user, externalLoginUser); err != nil {
		if _, ok := errors.AsType[user_model.ErrExternalLoginUserAlreadyExist](err); ok {
			outcome = "refused_already_linked"
		}
		return err
	}
	outcome = "linked"

	audit.RecordAs(ctx, user, audit_model.UserExternalLoginAdd, user,
		"external_id", externalLoginUser.ExternalID, "provider", externalLoginUser.Provider)

	externalID := externalLoginUser.ExternalID

	var tp structs.GitServiceType
	for _, s := range structs.SupportedFullGitService {
		if strings.EqualFold(s.Name(), gothUser.Provider) {
			tp = s
			break
		}
	}

	if tp.Name() != "" {
		return UpdateMigrationsByType(ctx, tp, externalID, user.ID)
	}

	return nil
}

// EnsureLinkExternalToUser link the gothUser to the user
func EnsureLinkExternalToUser(ctx context.Context, authSourceID int64, user *user_model.User, gothUser goth.User) error {
	externalLoginUser := toExternalLoginUser(authSourceID, user, gothUser)
	return user_model.EnsureLinkExternalToUser(ctx, externalLoginUser)
}

// UpdateMigrationsByType updates all migrated repositories' posterid from gitServiceType to replace originalAuthorID to posterID
func UpdateMigrationsByType(ctx context.Context, tp structs.GitServiceType, externalUserID string, userID int64) (err error) {
	ctx, span := tracer.Start(ctx, "external_migrations_claim", trace.WithAttributes(
		attribute.Int64("user_id", userID),
		attribute.String("git_service_type", tp.Name()),
	))
	outcome := "failed"
	defer func() {
		if outcome == "updated" {
			left, countErr := db.GetEngine(ctx).Table("issue").
				Where("repo_id IN (SELECT id FROM repository WHERE original_service_type = ?)", tp).
				And("original_author_id = ?", externalUserID).Count()
			if countErr == nil {
				span.SetAttributes(attribute.Int64("migrated_issues_left", left))
			}
		}
		span.SetAttributes(attribute.String("outcome", outcome))
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()
	// Skip update if externalUserID is not a valid numeric ID or exceeds int64
	if _, err := strconv.ParseInt(externalUserID, 10, 64); err != nil {
		outcome = "skipped_non_numeric_id"
		return nil
	}

	if err := issues_model.UpdateIssuesMigrationsByType(ctx, tp, externalUserID, userID); err != nil {
		return err
	}

	if err := issues_model.UpdateCommentsMigrationsByType(ctx, tp, externalUserID, userID); err != nil {
		return err
	}

	if err := repo_model.UpdateReleasesMigrationsByType(ctx, tp, externalUserID, userID); err != nil {
		return err
	}

	if err := issues_model.UpdateReactionsMigrationsByType(ctx, tp, externalUserID, userID); err != nil {
		return err
	}
	if err = issues_model.UpdateReviewsMigrationsByType(ctx, tp, externalUserID, userID); err != nil {
		return err
	}
	outcome = "updated"
	return nil
}
