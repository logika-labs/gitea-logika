// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	auth_model "gitea.dev/models/auth"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// Based on https://paragonie.com/blog/2015/04/secure-authentication-php-with-long-term-persistence#secure-remember-me-cookies

// The auth token consists of two parts: ID and token hash
// Every device login creates a new auth token with an individual id and hash.
// If a device uses the token to login into the instance, a fresh token gets generated which has the same id but a new hash.

var (
	ErrAuthTokenInvalidFormat    = util.NewInvalidArgumentErrorf("auth token has an invalid format")
	ErrAuthTokenExpired          = util.NewInvalidArgumentErrorf("auth token has expired")
	ErrAuthTokenInvalidHash      = util.NewInvalidArgumentErrorf("auth token is invalid")
	ErrAuthTokenRotationConflict = util.NewInvalidArgumentErrorf("auth token was rotated by another request")
)

func CheckAuthToken(ctx context.Context, value string) (_ *auth_model.AuthToken, err error) {
	if len(value) == 0 {
		return nil, nil //nolint:nilnil // the auth method is not applicable
	}

	ctx, span := tracer.Start(ctx, "auth_token_check", trace.WithAttributes(
		attribute.Int64("request_unix", int64(timeutil.TimeStampNow())),
	))
	outcome := "failed"
	defer func() {
		span.SetAttributes(attribute.String("outcome", outcome))
		if outcome != "failed" {
			endSpan(span, nil)
			return
		}
		endSpan(span, err)
	}()

	parts := strings.SplitN(value, ":", 2)
	if len(parts) != 2 {
		outcome = "refused_invalid_format"
		return nil, ErrAuthTokenInvalidFormat
	}

	t, err := auth_model.GetAuthTokenByID(ctx, parts[0])
	if err != nil {
		if errors.Is(err, util.ErrNotExist) {
			outcome = "refused_not_found"
			return nil, ErrAuthTokenExpired
		}
		return nil, err
	}
	span.SetAttributes(
		attribute.Int64("user_id", t.UserID),
		attribute.Int64("auth_token_expires_unix", int64(t.ExpiresUnix)),
	)

	if t.ExpiresUnix < timeutil.TimeStampNow() {
		outcome = "refused_expired"
		return nil, ErrAuthTokenExpired
	}

	hashedToken := sha256.Sum256([]byte(parts[1]))

	if !util.CryptoConstTimeEqual(t.TokenHash, hex.EncodeToString(hashedToken[:])) {
		// If an attacker steals a token and uses the token to create a new session the hash gets updated.
		// When the victim uses the old token the hashes don't match anymore and the victim should be notified about the compromised token.
		// Revoke the token so the attacker's rotated token (which shares this ID) can no longer be used.
		if err := auth_model.DeleteAuthTokenByID(ctx, t.ID); err != nil {
			return nil, err
		}
		_, err := auth_model.GetAuthTokenByID(ctx, t.ID)
		if err != nil && !errors.Is(err, util.ErrNotExist) {
			return nil, err
		}
		span.SetAttributes(attribute.Bool("auth_token_left", err == nil))
		outcome = "refused_hash_mismatch_revoked"
		return nil, ErrAuthTokenInvalidHash
	}

	outcome = "valid"
	return t, nil
}

func RegenerateAuthToken(ctx context.Context, t *auth_model.AuthToken) (_ *auth_model.AuthToken, _ string, err error) {
	ctx, span := tracer.Start(ctx, "auth_token_rotate", trace.WithAttributes(
		attribute.Int64("user_id", t.UserID),
		attribute.Int64("request_unix", int64(timeutil.TimeStampNow())),
		attribute.Int64("remember_days", int64(setting.LogInRememberDays)),
	))
	outcome := "failed"
	defer func() {
		span.SetAttributes(attribute.String("outcome", outcome))
		if outcome != "failed" {
			endSpan(span, nil)
			return
		}
		endSpan(span, err)
	}()

	token, hash := generateTokenAndHash()

	newToken := &auth_model.AuthToken{
		ID:          t.ID,
		TokenHash:   hash,
		UserID:      t.UserID,
		ExpiresUnix: timeutil.TimeStampNow().AddDuration(time.Duration(setting.LogInRememberDays*24) * time.Hour),
	}

	updated, err := auth_model.UpdateAuthTokenByID(ctx, newToken, t.TokenHash)
	if err != nil {
		return nil, "", err
	}
	if !updated {
		current, err := auth_model.GetAuthTokenByID(ctx, t.ID)
		if errors.Is(err, util.ErrNotExist) {
			outcome = "refused_not_found"
			return nil, "", ErrAuthTokenExpired
		}
		if err != nil {
			return nil, "", err
		}
		span.SetAttributes(attribute.Int64("auth_token_expires_unix", int64(current.ExpiresUnix)))
		if current.ExpiresUnix < timeutil.TimeStampNow() {
			outcome = "refused_expired"
			return nil, "", ErrAuthTokenExpired
		}
		outcome = "refused_rotation_conflict"
		return nil, "", ErrAuthTokenRotationConflict
	}

	outcome = "rotated"
	span.SetAttributes(attribute.Int64("auth_token_expires_unix", int64(newToken.ExpiresUnix)))
	return newToken, token, nil
}

func CreateAuthTokenForUserID(ctx context.Context, userID int64) (_ *auth_model.AuthToken, _ string, err error) {
	ctx, span := tracer.Start(ctx, "auth_token_create", trace.WithAttributes(
		attribute.Int64("user_id", userID),
		attribute.Int64("request_unix", int64(timeutil.TimeStampNow())),
		attribute.Int64("remember_days", int64(setting.LogInRememberDays)),
	))
	outcome := "failed"
	defer func() {
		span.SetAttributes(attribute.String("outcome", outcome))
		endSpan(span, err)
	}()

	t := &auth_model.AuthToken{
		UserID:      userID,
		ExpiresUnix: timeutil.TimeStampNow().AddDuration(time.Duration(setting.LogInRememberDays*24) * time.Hour),
	}

	t.ID = util.CryptoRandomString(10)

	token, hash := generateTokenAndHash()

	t.TokenHash = hash

	if err := auth_model.InsertAuthToken(ctx, t); err != nil {
		return nil, "", err
	}

	outcome = "created"
	span.SetAttributes(attribute.Int64("auth_token_expires_unix", int64(t.ExpiresUnix)))
	return t, token, nil
}

func generateTokenAndHash() (string, string) {
	buf := util.CryptoRandomBytes(32)

	token := hex.EncodeToString(buf)

	hashedToken := sha256.Sum256([]byte(token))

	return token, hex.EncodeToString(hashedToken[:])
}
