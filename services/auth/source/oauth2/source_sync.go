// Copyright 2024 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package oauth2

import (
	"context"
	"time"

	"gitea.dev/models/auth"
	"gitea.dev/models/db"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/log"
	"gitea.dev/modules/util"

	"github.com/markbates/goth"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/oauth2"
)

var tracer = otel.Tracer("gitea.dev/services/auth/source/oauth2")

// Sync causes this OAuth2 source to synchronize its users with the db.
func (source *Source) Sync(ctx context.Context, updateExisting bool) (err error) {
	log.Trace("Doing: SyncExternalUsers[%s] %d", source.AuthSource.Name, source.AuthSource.ID)

	ctx, span := tracer.Start(ctx, "oauth2_source_sync", trace.WithAttributes(
		attribute.Int64("auth_source_id", source.AuthSource.ID),
		attribute.Bool("update_existing", updateExisting),
	))
	outcome := "failed"
	var refreshed, disabled, disabledWithoutUser int
	defer func() {
		span.SetAttributes(
			attribute.String("outcome", outcome),
			attribute.Int64("external_users_refreshed", int64(refreshed)),
			attribute.Int64("external_users_disabled", int64(disabled)),
			attribute.Int64("external_logins_revoked_without_user", int64(disabledWithoutUser)),
		)
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()

	if !updateExisting {
		log.Info("SyncExternalUsers[%s] not running since updateExisting is false", source.AuthSource.Name)
		outcome = "skipped_not_updating_existing"
		return nil
	}

	provider, err := createProvider(source.AuthSource.Name, source)
	if err != nil {
		return err
	}

	if !provider.RefreshTokenAvailable() {
		log.Trace("SyncExternalUsers[%s] provider doesn't support refresh tokens, can't synchronize", source.AuthSource.Name)
		outcome = "skipped_no_refresh_tokens"
		return nil
	}

	opts := user_model.FindExternalUserOptions{
		HasRefreshToken: true,
		Expired:         true,
		LoginSourceID:   source.AuthSource.ID,
	}
	err = db.IterateByColumn(ctx, "external_id", opts.ToConds(), func(ctx context.Context, u *user_model.ExternalLoginUser) error {
		result, err := source.refresh(ctx, provider, u)
		switch result {
		case "refreshed":
			refreshed++
		case "disabled":
			disabled++
		case "revoked_without_user":
			disabledWithoutUser++
		}
		return err
	})
	if err == nil {
		outcome = "done"
	}
	return err
}

func (source *Source) refresh(ctx context.Context, provider goth.Provider, u *user_model.ExternalLoginUser) (result string, _ error) {
	log.Trace("Syncing login_source_id=%d external_id=%s expiration=%s", u.LoginSourceID, u.ExternalID, u.ExpiresAt)

	shouldDisable := false

	token, err := provider.RefreshToken(u.RefreshToken)
	if err != nil {
		if err, ok := err.(*oauth2.RetrieveError); ok && err.ErrorCode == "invalid_grant" {
			// this signals that the token is not valid and the user should be disabled
			shouldDisable = true
		} else {
			return "", err
		}
	}

	user, hasUser, err := user_model.GetIndividualUserByLoginSource(ctx, auth.OAuth2, u.LoginSourceID, u.ExternalID)
	if err != nil {
		return "", err
	}

	// If the grant is no longer valid, disable the user and
	// delete local tokens. If the OAuth2 provider still
	// recognizes them as a valid user, they will be able to login
	// via their provider and reactivate their account.
	if shouldDisable {
		result = util.Iif(hasUser, "disabled", "revoked_without_user")
		return result, db.WithTx(ctx, func(ctx context.Context) error {
			if hasUser {
				log.Info("SyncExternalUsers[%s] disabling user %d", source.AuthSource.Name, user.ID)
				user.IsActive = false
				if err := user_model.UpdateUserCols(ctx, user, "is_active"); err != nil {
					return err
				}
			}

			// HINT: OAUTH-AUTO-SYNC-USER-ACTIVATION
			// Delete stored tokens, since they are invalid. This also prevents us from checking this in subsequent runs.
			u.AccessToken = ""
			u.RefreshToken = ""
			u.ExpiresAt = time.Time{}

			return user_model.UpdateExternalUserByExternalID(ctx, u)
		})
	}

	// Otherwise, update the tokens
	u.AccessToken = token.AccessToken
	u.ExpiresAt = token.Expiry

	// Some providers only update access tokens provide a new
	// refresh token, so avoid updating it if it's empty
	if token.RefreshToken != "" {
		u.RefreshToken = token.RefreshToken
	}

	err = user_model.UpdateExternalUserByExternalID(ctx, u)

	return "refreshed", err
}
