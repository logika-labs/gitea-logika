// Copyright 2014 The Gogs Authors. All rights reserved.
// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package auth

import (
	"context"
	"encoding/hex"
	"strings"
	"time"

	"gitea.dev/models/db"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"xorm.io/builder"
)

var tracer = otel.Tracer("gitea.dev/models/auth")

func endSpan(span trace.Span, err error) {
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.End()
}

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
	ctx, span := tracer.Start(ctx, "access_token_create", trace.WithAttributes(
		attribute.Int64("user_id", t.UID),
		attribute.String("token_scope", string(t.Scope)),
	))
	defer func() { endSpan(span, err) }()
	t.setNewTokenValue()
	rows, err := db.GetEngine(ctx).Insert(t)
	if err != nil {
		return err
	}
	stored, _, err := db.Get[AccessToken](ctx, builder.Eq{"id": t.ID})
	if err != nil {
		return err
	}
	span.SetAttributes(
		attribute.Int64("token_id", t.ID),
		attribute.Int64("token_length", int64(len(t.Token))),
		attribute.Int64("rows_inserted", rows),
	)
	if stored != nil {
		span.SetAttributes(
			attribute.Int64("token_owner_id", stored.UID),
			attribute.String("token_scope_stored", string(stored.Scope)),
		)
	}
	return nil
}

// RegenerateAccessToken regenerates the token value of an existing access token owned by userID, keeping its name and scope.
func RegenerateAccessToken(ctx context.Context, id, userID int64) (_ *AccessToken, err error) {
	ctx, span := tracer.Start(ctx, "access_token_regenerate", trace.WithAttributes(
		attribute.Int64("token_id", id),
		attribute.Int64("user_id", userID),
	))
	outcome := "failed"
	defer func() {
		span.SetAttributes(attribute.String("outcome", outcome))
		endSpan(span, util.Iif(outcome == "refused_not_found", nil, err))
	}()
	t := &AccessToken{}
	has, err := db.GetEngine(ctx).Where("id=? AND uid=?", id, userID).Get(t)
	if err != nil {
		return nil, err
	} else if !has {
		outcome = "refused_not_found"
		return nil, util.NewNotExistErrorf("access token not found")
	}
	oldHash := t.TokenHash
	span.SetAttributes(attribute.Int64("token_owner_id", t.UID))

	t.setNewTokenValue()
	rows, err := db.GetEngine(ctx).ID(t.ID).Cols("token_hash", "token_salt", "token_last_eight").NoAutoTime().Update(t)
	if err != nil {
		return nil, err
	}
	stored, _, err := db.Get[AccessToken](ctx, builder.Eq{"id": t.ID})
	if err != nil {
		return nil, err
	}
	span.SetAttributes(
		attribute.Int64("rows_updated", rows),
		attribute.Bool("token_hash_changed", stored != nil && stored.TokenHash != oldHash),
		attribute.Int64("token_length", int64(len(t.Token))),
	)
	outcome = "regenerated"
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
	ctx, span := tracer.Start(ctx, "access_token_auth", trace.WithAttributes(
		attribute.Int64("token_length", int64(len(token))),
	))
	outcome := "failed"
	defer func() {
		span.SetAttributes(attribute.String("outcome", outcome))
		if found != nil {
			span.SetAttributes(
				attribute.Int64("token_id", found.ID),
				attribute.Int64("token_owner_id", found.UID),
				attribute.Bool("token_last_eight_matches", len(token) >= 8 && found.TokenLastEight == token[len(token)-8:]),
			)
		}
		endSpan(span, util.Iif(strings.HasPrefix(outcome, "refused"), nil, err)) // a refusal of the client's token is no error of ours
	}()
	if len(token) < 8 {
		outcome = "refused_too_short"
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
			outcome = "matched_cached"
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
	span.SetAttributes(attribute.Int64("candidate_count", int64(len(tokens))))
	if len(tokens) == 0 {
		outcome = "refused_unknown"
		return nil, util.NewNotExistErrorf("access token not found")
	}

	for _, t := range tokens {
		tempHash := HashToken(token, t.TokenSalt)
		if util.CryptoConstTimeEqual(t.TokenHash, tempHash) {
			TokenCache().Add(cacheKey, &TokenCacheItem{TokenID: t.ID, TokenHash: t.TokenHash})
			outcome = "matched"
			return &t, nil
		}
	}
	outcome = "refused_hash_mismatch"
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
	ctx, span := tracer.Start(ctx, "access_token_delete", trace.WithAttributes(
		attribute.Int64("token_id", id),
		attribute.Int64("user_id", userID),
	))
	outcome := "failed"
	defer func() {
		span.SetAttributes(attribute.String("outcome", outcome))
		endSpan(span, util.Iif(strings.HasPrefix(outcome, "refused"), nil, err)) // a refusal of the client's token is no error of ours
	}()
	before, _, err := db.Get[AccessToken](ctx, builder.Eq{"id": id})
	if err != nil {
		return err
	}
	if before != nil {
		span.SetAttributes(attribute.Int64("token_owner_id", before.UID))
	}
	cnt, err := db.GetEngine(ctx).ID(id).Delete(&AccessToken{UID: userID})
	if err != nil {
		return err
	}
	left, err := db.GetEngine(ctx).ID(id).Count(new(AccessToken))
	if err != nil {
		return err
	}
	span.SetAttributes(
		attribute.Int64("rows_deleted", cnt),
		attribute.Int64("token_rows_left", left),
	)
	if cnt != 1 {
		outcome = "refused_not_found"
		return util.NewNotExistErrorf("access token not found")
	}
	outcome = "deleted"
	return nil
}
