// Copyright 2022 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package packages

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	auth_model "gitea.dev/models/auth"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/log"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/util"

	"github.com/golang-jwt/jwt/v5"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

type packageClaims struct {
	jwt.RegisteredClaims
	PackageMeta
}
type PackageMeta struct {
	UserID            int64
	Scope             auth_model.AccessTokenScope
	ActionsUserTaskID int64
}

func CreateAuthorizationToken(u *user_model.User, packageScope auth_model.AccessTokenScope) (_ string, err error) {
	now := time.Now()

	actionsUserTaskID, _ := user_model.GetActionsUserTaskID(u)
	_, span := tracer.Start(context.Background(), "package_token_create", trace.WithAttributes(
		attribute.Int64("actor_id", u.ID),
		attribute.String("package_token_scope", string(packageScope)),
		attribute.Int64("package_token_task_id", actionsUserTaskID),
		attribute.Int64("package_token_ttl_seconds", int64(24*time.Hour/time.Second)),
	))
	defer func() { finishSpan(span, err, util.Iif(err == nil, "created", "failed")) }()
	claims := packageClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(now.Add(24 * time.Hour)),
			NotBefore: jwt.NewNumericDate(now),
		},
		PackageMeta: PackageMeta{
			UserID:            u.ID,
			Scope:             packageScope,
			ActionsUserTaskID: actionsUserTaskID,
		},
	}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)

	tokenString, err := token.SignedString(setting.GetGeneralTokenSigningSecret())
	if err != nil {
		return "", err
	}

	return tokenString, nil
}

func ParseAuthorizationRequest(req *http.Request) (meta *PackageMeta, err error) {
	h := req.Header.Get("Authorization")
	_, span := tracer.Start(req.Context(), "package_token_parse", trace.WithAttributes(attribute.Int("auth_header_length", len(h))))
	outcome := "accepted"
	defer func() {
		if err != nil {
			outcome = util.Iif(outcome == "refused_malformed", outcome, "refused_invalid_token")
		}
		if meta != nil {
			span.SetAttributes(attribute.Int64("package_token_user_id", meta.UserID), attribute.Int64("package_token_task_id", meta.ActionsUserTaskID))
		}
		finishSpan(span, nil, outcome) // a bad token is the client's, the caller answers 401
	}()
	if h == "" {
		outcome = "none"
		return nil, nil //nolint:nilnil // the auth method is not applicable
	}

	parts := strings.SplitN(h, " ", 2)
	if len(parts) != 2 {
		log.Error("split token failed: Authorization header of %d bytes has no scheme", len(h))
		outcome = "refused_malformed"
		return nil, errors.New("split token failed")
	}
	span.SetAttributes(attribute.String("auth_scheme", parts[0]), attribute.Int64("token_length", int64(len(parts[1]))))

	meta, expiresIn, err := parseAuthorizationToken(parts[1])
	if expiresIn != nil {
		span.SetAttributes(attribute.Int64("package_token_expires_in_seconds", *expiresIn))
	}
	return meta, err
}

func ParseAuthorizationToken(tokenStr string) (*PackageMeta, error) {
	meta, _, err := parseAuthorizationToken(tokenStr)
	return meta, err
}

// parseAuthorizationToken also gives the seconds until the token expires, when its claims could be read
func parseAuthorizationToken(tokenStr string) (*PackageMeta, *int64, error) {
	token, err := jwt.ParseWithClaims(tokenStr, &packageClaims{}, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method: %v", t.Header["alg"])
		}
		return setting.GetGeneralTokenSigningSecret(), nil
	})
	var expiresIn *int64
	if token != nil {
		if c, ok := token.Claims.(*packageClaims); ok && c.ExpiresAt != nil {
			secs := int64(time.Until(c.ExpiresAt.Time) / time.Second)
			expiresIn = &secs
		}
	}
	if err != nil {
		return nil, expiresIn, err
	}

	c, ok := token.Claims.(*packageClaims)
	if !token.Valid || !ok {
		return nil, expiresIn, errors.New("invalid token claim")
	}

	return &c.PackageMeta, expiresIn, nil
}
