// Copyright 2014 The Gogs Authors. All rights reserved.
// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package auth

import (
	"context"
	"encoding/hex"
	"time"

	"gitea.dev/models/db"
	"gitea.dev/modules/logika"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"xorm.io/builder"
)

// AccessToken represents a personal access token.
type AccessToken struct {
	ID             int64 `xorm:"pk autoincr"`
	UID            int64 `xorm:"INDEX"`
	Name           string
	Token          string `xorm:"-"`
	TokenHash      string `xorm:"UNIQUE"` // sha256 of token
	TokenSalt      string
	TokenLastEight string `xorm:"INDEX token_last_eight"`
	Scope          AccessTokenScope

	CreatedUnix       timeutil.TimeStamp `xorm:"INDEX created"`
	UpdatedUnix       timeutil.TimeStamp `xorm:"INDEX updated"`
	HasRecentActivity bool               `xorm:"-"`
	HasUsed           bool               `xorm:"-"`
}

// AfterLoad is invoked from XORM after setting the values of all fields of this object.
func (t *AccessToken) AfterLoad() {
	t.HasUsed = t.UpdatedUnix > t.CreatedUnix
	t.HasRecentActivity = t.UpdatedUnix.AddDuration(7*24*time.Hour) > timeutil.TimeStampNow()
}

func init() {
	db.RegisterModel(new(AccessToken))
}

// setNewTokenValue generates a fresh random token value and fills in its salt, hash, and last-eight.
func (t *AccessToken) setNewTokenValue() {
	salt := util.CryptoRandomString(10)
	token := util.CryptoRandomBytes(20)
	t.TokenSalt = salt
	t.Token = hex.EncodeToString(token)
	t.TokenHash = HashToken(t.Token, t.TokenSalt)
	t.TokenLastEight = t.Token[len(t.Token)-8:]
}

// NewAccessToken creates new access token.
func NewAccessToken(ctx context.Context, t *AccessToken) (err error) {
	ctx, span := logika.Tracer.Start(ctx, "access_token_issue", trace.WithAttributes(
		attribute.String("access_token_action", "create"),
		attribute.Int64("user_id", t.UID),
		attribute.String("access_token_scope", string(t.Scope)),
	))
	defer func() {
		logika.Fail(span, err)
		span.End()
	}()
	t.setNewTokenValue()
	n, err := db.GetEngine(ctx).Insert(t)
	span.SetAttributes(
		attribute.Int64("access_token_id", t.ID),
		attribute.Int("access_token_value_length", len(t.Token)),
		attribute.Int("access_token_last_eight_length", len(t.TokenLastEight)),
		attribute.Int64("access_token_rows_stored", n),
		attribute.String("outcome", util.Iif(err == nil, "issued", "failed")),
	)
	return err
}

// RegenerateAccessToken regenerates the token value of an existing access token owned by userID, keeping its name and scope.
func RegenerateAccessToken(ctx context.Context, id, userID int64) (_ *AccessToken, err error) {
	ctx, span := logika.Tracer.Start(ctx, "access_token_issue", trace.WithAttributes(
		attribute.String("access_token_action", "regenerate"),
		attribute.Int64("user_id", userID),
		attribute.Int64("access_token_id", id),
	))
	outcome := "failed"
	defer func() {
		span.SetAttributes(attribute.String("outcome", outcome))
		if outcome == "failed" {
			logika.Fail(span, err)
		}
		span.End()
	}()
	t := &AccessToken{}
	has, err := db.GetEngine(ctx).Where("id=? AND uid=?", id, userID).Get(t)
	if err != nil {
		return nil, err
	} else if !has {
		outcome = "refused_not_found"
		return nil, util.NewNotExistErrorf("access token not found")
	}
	span.SetAttributes(attribute.Int64("token_owner_user_id", t.UID), attribute.String("access_token_scope", string(t.Scope)))

	t.setNewTokenValue()
	n, err := db.GetEngine(ctx).ID(t.ID).Cols("token_hash", "token_salt", "token_last_eight").NoAutoTime().Update(t)
	if err != nil {
		return nil, err
	}
	span.SetAttributes(
		attribute.Int("access_token_value_length", len(t.Token)),
		attribute.Int("access_token_last_eight_length", len(t.TokenLastEight)),
		attribute.Int64("access_token_rows_stored", n),
	)
	outcome = "issued"
	return t, nil
}

// DisplayPublicOnly whether to display this as a public-only token.
func (t *AccessToken) DisplayPublicOnly() bool {
	publicOnly, err := t.Scope.PublicOnly()
	if err != nil {
		return false
	}
	return publicOnly
}

// GetAccessTokenBySHA returns access token by given token value
func GetAccessTokenBySHA(ctx context.Context, token string) (found *AccessToken, err error) {
	ctx, span := logika.Tracer.Start(ctx, "access_token_lookup", trace.WithAttributes(
		attribute.Int("access_token_presented_length", len(token)),
	))
	outcome := "failed"
	defer func() {
		span.SetAttributes(attribute.String("outcome", outcome))
		if found != nil {
			span.SetAttributes(attribute.Int64("access_token_id", found.ID), attribute.Int64("user_id", found.UID))
		}
		if outcome == "failed" {
			logika.Fail(span, err)
		}
		span.End()
	}()
	if len(token) < 8 {
		outcome = "refused_malformed"
		return nil, util.NewNotExistErrorf("access token not found")
	}

	cacheKey := "access:" + token
	lastEight := token[len(token)-8:]
	if cached, _ := TokenCache().Get(cacheKey); cached != nil {
		// Re-get the token from the db in case it has been deleted or regenerated in the intervening period
		accessToken := &AccessToken{}
		has, err := db.GetEngine(ctx).ID(cached.TokenID).Get(accessToken)
		if err != nil {
			return nil, err
		}
		if has && util.CryptoConstTimeEqual(accessToken.TokenHash, cached.TokenHash) {
			outcome = "found_cached"
			return accessToken, nil
		}
		// either the token has been deleted or changed, invalidate the cache
		TokenCache().Remove(cacheKey)
	}

	var tokens []AccessToken
	err = db.GetEngine(ctx).Table(&AccessToken{}).Where("token_last_eight = ?", lastEight).Find(&tokens)
	if err != nil {
		return nil, err
	}
	span.SetAttributes(attribute.Int("access_token_candidates", len(tokens)))
	if len(tokens) == 0 {
		outcome = "refused_unknown_token"
		return nil, util.NewNotExistErrorf("access token not found")
	}

	for _, t := range tokens {
		tempHash := HashToken(token, t.TokenSalt)
		if util.CryptoConstTimeEqual(t.TokenHash, tempHash) {
			TokenCache().Add(cacheKey, &TokenCacheItem{TokenID: t.ID, TokenHash: t.TokenHash})
			outcome = "found"
			return &t, nil
		}
	}
	outcome = "refused_unknown_token"
	return nil, util.NewNotExistErrorf("access token not found")
}

// AccessTokenByNameExists checks if a token name has been used already by a user.
func AccessTokenByNameExists(ctx context.Context, token *AccessToken) (bool, error) {
	return db.GetEngine(ctx).Table("access_token").Where("name = ?", token.Name).And("uid = ?", token.UID).Exist()
}

// ListAccessTokensOptions contain filter options
type ListAccessTokensOptions struct {
	db.ListOptions
	Name   string
	UserID int64
}

func (opts ListAccessTokensOptions) ToConds() builder.Cond {
	cond := builder.NewCond()
	// user id is required, otherwise it will return all result which maybe a possible bug
	cond = cond.And(builder.Eq{"uid": opts.UserID})
	if len(opts.Name) > 0 {
		cond = cond.And(builder.Eq{"name": opts.Name})
	}
	return cond
}

func (opts ListAccessTokensOptions) ToOrders() string {
	return "created_unix DESC"
}

// UpdateAccessToken updates information of access token.
func UpdateAccessToken(ctx context.Context, t *AccessToken) error {
	_, err := db.GetEngine(ctx).ID(t.ID).AllCols().Update(t)
	return err
}

// GetAccessTokenByID returns the access token with the given ID owned by userID.
func GetAccessTokenByID(ctx context.Context, id, userID int64) (*AccessToken, error) {
	t, has, err := db.Get[AccessToken](ctx, builder.Eq{"id": id, "uid": userID})
	if err != nil {
		return nil, err
	} else if !has {
		return nil, util.NewNotExistErrorf("access token not found")
	}
	return t, nil
}

// DeleteAccessTokenByID deletes access token by given ID.
func DeleteAccessTokenByID(ctx context.Context, id, userID int64) (err error) {
	ctx, span := logika.Tracer.Start(ctx, "access_token_delete", trace.WithAttributes(
		attribute.Int64("access_token_id", id),
		attribute.Int64("user_id", userID),
	))
	outcome := "failed"
	defer func() {
		span.SetAttributes(attribute.String("outcome", outcome))
		if outcome == "failed" {
			logika.Fail(span, err)
		}
		span.End()
	}()
	cnt, err := db.GetEngine(ctx).ID(id).Delete(&AccessToken{UID: userID})
	if err != nil {
		return err
	}
	span.SetAttributes(attribute.Int64("access_token_rows_deleted", cnt))
	if cnt != 1 {
		outcome = "refused_not_found"
		return util.NewNotExistErrorf("access token not found")
	}
	outcome = "deleted"
	return nil
}
