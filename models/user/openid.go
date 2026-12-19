// Copyright 2017 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package user

import (
	"context"
	"fmt"

	"gitea.dev/models/db"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"xorm.io/builder"
)

// UserOpenID is the list of all OpenID identities of a user.
// Since this is a middle table, name it OpenID is not suitable, so we ignore the lint here
type UserOpenID struct { //revive:disable-line:exported
	ID   int64  `xorm:"pk autoincr"`
	UID  int64  `xorm:"INDEX NOT NULL"`
	URI  string `xorm:"UNIQUE NOT NULL"`
	Show bool   `xorm:"DEFAULT false"`
}

func init() {
	db.RegisterModel(new(UserOpenID))
}

// GetUserOpenIDs returns all openid addresses that belongs to given user.
func GetUserOpenIDs(ctx context.Context, uid int64) ([]*UserOpenID, error) {
	openids := make([]*UserOpenID, 0, 5)
	if err := db.GetEngine(ctx).
		Where("uid=?", uid).
		Asc("id").
		Find(&openids); err != nil {
		return nil, err
	}

	return openids, nil
}

// isOpenIDUsed returns true if the openid has been used.
func isOpenIDUsed(ctx context.Context, uri string) (bool, error) {
	if len(uri) == 0 {
		return true, nil
	}

	return db.Exist[UserOpenID](ctx, builder.Eq{"uri": uri})
}

// ErrOpenIDAlreadyUsed represents a "OpenIDAlreadyUsed" kind of error.
type ErrOpenIDAlreadyUsed struct {
	OpenID string
}

// IsErrOpenIDAlreadyUsed checks if an error is a ErrOpenIDAlreadyUsed.
func IsErrOpenIDAlreadyUsed(err error) bool {
	_, ok := err.(ErrOpenIDAlreadyUsed)
	return ok
}

func (err ErrOpenIDAlreadyUsed) Error() string {
	return fmt.Sprintf("OpenID already in use [oid: %s]", err.OpenID)
}

func (err ErrOpenIDAlreadyUsed) Unwrap() error {
	return util.ErrAlreadyExist
}

// AddUserOpenID adds an pre-verified/normalized OpenID URI to given user.
// NOTE: make sure openid.URI is normalized already
func AddUserOpenID(ctx context.Context, openid *UserOpenID) (err error) {
	ctx, span := tracer.Start(ctx, "openid_add", trace.WithAttributes(attribute.Int64("user_id", openid.UID)))
	outcome := "failed"
	defer func() {
		span.SetAttributes(attribute.String("outcome", outcome))
		endSpan(span, util.Iif(outcome == "refused_used", nil, err))
	}()
	used, err := isOpenIDUsed(ctx, openid.URI)
	if err != nil {
		return err
	} else if used {
		outcome = "refused_used"
		return ErrOpenIDAlreadyUsed{openid.URI}
	}

	if err = db.Insert(ctx, openid); err != nil {
		return err
	}
	rows, err := db.GetEngine(ctx).Where(builder.Eq{"uri": openid.URI}).Count(new(UserOpenID))
	span.SetAttributes(attribute.Int64("openid_rows_with_uri", rows))
	outcome = "added"
	return err
}

// GetUserOpenIDByID returns the OpenID with the given ID owned by uid.
func GetUserOpenIDByID(ctx context.Context, id, uid int64) (*UserOpenID, error) {
	oid, has, err := db.Get[UserOpenID](ctx, builder.Eq{"id": id, "uid": uid})
	if err != nil {
		return nil, err
	} else if !has {
		return nil, util.NewNotExistErrorf("OpenID is unknown")
	}
	return oid, nil
}

// DeleteUserOpenID deletes an openid address of given user.
func DeleteUserOpenID(ctx context.Context, openid *UserOpenID) (err error) {
	ctx, span := tracer.Start(ctx, "openid_delete", trace.WithAttributes(
		attribute.Int64("user_id", openid.UID),
		attribute.Int64("openid_id", openid.ID),
	))
	var deleted int64
	defer func() {
		span.SetAttributes(attribute.Int64("rows_deleted", deleted))
		endSpan(span, err)
	}()
	// ask to check UID
	address := UserOpenID{
		UID: openid.UID,
	}
	if openid.ID > 0 {
		deleted, err = db.GetEngine(ctx).ID(openid.ID).Delete(&address)
	} else {
		deleted, err = db.GetEngine(ctx).
			Where("openid=?", openid.URI).
			Delete(&address)
	}

	if err != nil {
		return err
	} else if deleted != 1 {
		return util.NewNotExistErrorf("OpenID is unknown")
	}
	return nil
}

// ToggleUserOpenIDVisibility toggles visibility of an openid address of given user.
func ToggleUserOpenIDVisibility(ctx context.Context, id int64, user *User) error {
	affected, err := db.GetEngine(ctx).Exec("update `user_open_id` set `show` = not `show` where `id` = ? AND uid = ?", id, user.ID)
	if err != nil {
		return err
	}
	if n, _ := affected.RowsAffected(); n != 1 {
		return util.NewNotExistErrorf("OpenID is unknown")
	}
	return nil
}
