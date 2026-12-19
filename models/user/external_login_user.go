// Copyright 2017 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package user

import (
	"context"
	"fmt"
	"time"

	"gitea.dev/models/db"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"xorm.io/builder"
)

// ErrExternalLoginUserAlreadyExist represents a "ExternalLoginUserAlreadyExist" kind of error.
type ErrExternalLoginUserAlreadyExist struct {
	ExternalID    string
	UserID        int64
	LoginSourceID int64
}

func (err ErrExternalLoginUserAlreadyExist) Error() string {
	return fmt.Sprintf("external login user already exists [externalID: %s, userID: %d, loginSourceID: %d]", err.ExternalID, err.UserID, err.LoginSourceID)
}

func (err ErrExternalLoginUserAlreadyExist) Unwrap() error {
	return util.ErrAlreadyExist
}

// ErrExternalLoginUserNotExist represents a "ExternalLoginUserNotExist" kind of error.
type ErrExternalLoginUserNotExist struct {
	UserID        int64
	LoginSourceID int64
}

func (err ErrExternalLoginUserNotExist) Error() string {
	return fmt.Sprintf("external login user link does not exists [userID: %d, loginSourceID: %d]", err.UserID, err.LoginSourceID)
}

func (err ErrExternalLoginUserNotExist) Unwrap() error {
	return util.ErrNotExist
}

// ExternalLoginUser makes the connecting between some existing user and additional external login sources
type ExternalLoginUser struct {
	ExternalID        string         `xorm:"pk NOT NULL"`
	UserID            int64          `xorm:"INDEX NOT NULL"`
	LoginSourceID     int64          `xorm:"pk NOT NULL"`
	RawData           map[string]any `xorm:"TEXT JSON"`
	Provider          string         `xorm:"index VARCHAR(25)"`
	Email             string
	Name              string
	FirstName         string
	LastName          string
	NickName          string
	Description       string
	AvatarURL         string `xorm:"TEXT"`
	Location          string
	AccessToken       string `xorm:"TEXT"`
	AccessTokenSecret string `xorm:"TEXT"`
	RefreshToken      string `xorm:"TEXT"`
	ExpiresAt         time.Time
}

type ExternalUserMigrated interface {
	GetExternalName() string
	GetExternalID() int64
}

type ExternalUserRemappable interface {
	GetUserID() int64
	RemapExternalUser(externalName string, externalID, userID int64) error
	ExternalUserMigrated
}

func init() {
	db.RegisterModel(new(ExternalLoginUser))
}

// GetExternalLogin checks if a externalID in loginSourceID scope already exists
func GetExternalLogin(ctx context.Context, loginSourceID int64, externalID string) (*ExternalLoginUser, bool, error) {
	return db.Get[ExternalLoginUser](ctx, builder.Eq{
		"external_id":     externalID,
		"login_source_id": loginSourceID,
	})
}

// LinkExternalToUser link the external user to the user
func LinkExternalToUser(ctx context.Context, user *User, externalLoginUser *ExternalLoginUser) (err error) {
	ctx, span := tracer.Start(ctx, "external_login_link", trace.WithAttributes(
		attribute.Int64("user_id", user.ID),
		attribute.Int64("external_login_user_id_requested", externalLoginUser.UserID),
		attribute.Int64("auth_source_id", externalLoginUser.LoginSourceID),
	))
	outcome := "failed"
	defer func() {
		span.SetAttributes(attribute.String("outcome", outcome))
		endSpan(span, util.Iif(outcome == "refused_already_linked", nil, err))
	}()
	has, err := db.Exist[ExternalLoginUser](ctx, builder.Eq{
		"external_id":     externalLoginUser.ExternalID,
		"login_source_id": externalLoginUser.LoginSourceID,
	})
	if err != nil {
		return err
	} else if has {
		outcome = "refused_already_linked"
		return ErrExternalLoginUserAlreadyExist{externalLoginUser.ExternalID, user.ID, externalLoginUser.LoginSourceID}
	}

	if _, err = db.GetEngine(ctx).Insert(externalLoginUser); err != nil {
		return err
	}
	if err = setExternalLinkOwnerAfter(ctx, span, externalLoginUser); err != nil {
		return err
	}
	outcome = "linked"
	return nil
}

// setExternalLinkOwnerAfter logs which user the stored link of the external account points at.
func setExternalLinkOwnerAfter(ctx context.Context, span trace.Span, external *ExternalLoginUser) error {
	stored, has, err := GetExternalLogin(ctx, external.LoginSourceID, external.ExternalID)
	if err != nil {
		return err
	}
	if has {
		span.SetAttributes(attribute.Int64("external_login_user_id_after", stored.UserID))
	}
	return nil
}

// RemoveAccountLink will remove all external login sources for the given user
func RemoveAccountLink(ctx context.Context, user *User, loginSourceID int64) (_ int64, err error) {
	ctx, span := tracer.Start(ctx, "external_login_unlink", trace.WithAttributes(
		attribute.Int64("user_id", user.ID),
		attribute.Int64("auth_source_id", loginSourceID),
	))
	defer func() { endSpan(span, err) }()
	deleted, err := db.GetEngine(ctx).Delete(&ExternalLoginUser{UserID: user.ID, LoginSourceID: loginSourceID})
	if err != nil {
		return deleted, err
	}
	left, err := db.GetEngine(ctx).Where(builder.Eq{"user_id": user.ID, "login_source_id": loginSourceID}).Count(new(ExternalLoginUser))
	if err != nil {
		return deleted, err
	}
	span.SetAttributes(
		attribute.Int64("rows_deleted", deleted),
		attribute.Int64("external_login_rows_left", left),
	)
	if deleted < 1 {
		return deleted, ErrExternalLoginUserNotExist{user.ID, loginSourceID}
	}
	return deleted, err
}

// RemoveAllAccountLinks will remove all external login sources for the given user
func RemoveAllAccountLinks(ctx context.Context, user *User) (err error) {
	ctx, span := tracer.Start(ctx, "external_login_unlink_all", trace.WithAttributes(
		attribute.Int64("user_id", user.ID),
	))
	defer func() { endSpan(span, err) }()
	othersBefore, err := db.GetEngine(ctx).Where("user_id <> ?", user.ID).Count(new(ExternalLoginUser))
	if err != nil {
		return err
	}
	n, err := db.GetEngine(ctx).Delete(&ExternalLoginUser{UserID: user.ID})
	if err != nil {
		return err
	}
	others, err := db.GetEngine(ctx).Where("user_id <> ?", user.ID).Count(new(ExternalLoginUser))
	if err != nil {
		return err
	}
	left, err := db.GetEngine(ctx).Where("user_id = ?", user.ID).Count(new(ExternalLoginUser))
	if err != nil {
		return err
	}
	span.SetAttributes(attribute.Int64("rows_deleted", n), attribute.Int64("external_login_rows_left", left), attribute.Int64("external_login_rows_of_others_before", othersBefore), attribute.Int64("external_login_rows_of_others_after", others))
	return nil
}

// RemoveExternalLoginByExternalID removes a specific external login link by its provider-side identifier.
func RemoveExternalLoginByExternalID(ctx context.Context, loginSourceID int64, externalID string) error {
	_, err := db.GetEngine(ctx).Where("external_id=? AND login_source_id=?", externalID, loginSourceID).Delete(new(ExternalLoginUser))
	return err
}

// GetUserIDByExternalUserID get user id according to provider and userID
func GetUserIDByExternalUserID(ctx context.Context, provider, userID string) (int64, error) {
	var id int64
	_, err := db.GetEngine(ctx).Table("external_login_user").
		Select("user_id").
		Where("provider=?", provider).
		And("external_id=?", userID).
		Get(&id)
	if err != nil {
		return 0, err
	}
	return id, nil
}

// UpdateExternalUserByExternalID updates an external user's information
func UpdateExternalUserByExternalID(ctx context.Context, external *ExternalLoginUser) (err error) {
	ctx, span := tracer.Start(ctx, "external_login_update", trace.WithAttributes(
		attribute.Int64("external_login_user_id_requested", external.UserID),
		attribute.Int64("auth_source_id", external.LoginSourceID),
	))
	defer func() { endSpan(span, err) }()
	before, has, err := GetExternalLogin(ctx, external.LoginSourceID, external.ExternalID)
	if err != nil {
		return err
	} else if !has {
		return ErrExternalLoginUserNotExist{external.UserID, external.LoginSourceID}
	}
	span.SetAttributes(attribute.Int64("external_login_user_id_before", before.UserID))

	if _, err = db.GetEngine(ctx).Where("external_id=? AND login_source_id=?", external.ExternalID, external.LoginSourceID).AllCols().Update(external); err != nil {
		return err
	}
	return setExternalLinkOwnerAfter(ctx, span, external)
}

// EnsureLinkExternalToUser link the external user to the user
func EnsureLinkExternalToUser(ctx context.Context, external *ExternalLoginUser) (err error) {
	ctx, span := tracer.Start(ctx, "external_login_update", trace.WithAttributes(
		attribute.Int64("external_login_user_id_requested", external.UserID),
		attribute.Int64("auth_source_id", external.LoginSourceID),
	))
	defer func() { endSpan(span, err) }()
	before, has, err := GetExternalLogin(ctx, external.LoginSourceID, external.ExternalID)
	if err != nil {
		return err
	}

	if has {
		span.SetAttributes(attribute.Int64("external_login_user_id_before", before.UserID))
		if _, err = db.GetEngine(ctx).Where("external_id=? AND login_source_id=?", external.ExternalID, external.LoginSourceID).AllCols().Update(external); err != nil {
			return err
		}
		return setExternalLinkOwnerAfter(ctx, span, external)
	}

	if _, err = db.GetEngine(ctx).Insert(external); err != nil {
		return err
	}
	return setExternalLinkOwnerAfter(ctx, span, external)
}

// FindExternalUserOptions represents an options to find external users
type FindExternalUserOptions struct {
	db.ListOptions
	Provider        string
	UserID          int64
	LoginSourceID   int64
	HasRefreshToken bool
	Expired         bool
	OrderBy         string
}

func (opts FindExternalUserOptions) ToConds() builder.Cond {
	cond := builder.NewCond()
	if len(opts.Provider) > 0 {
		cond = cond.And(builder.Eq{"provider": opts.Provider})
	}
	if opts.UserID > 0 {
		cond = cond.And(builder.Eq{"user_id": opts.UserID})
	}
	if opts.Expired {
		cond = cond.And(builder.Lt{"expires_at": time.Now()})
	}
	if opts.HasRefreshToken {
		cond = cond.And(builder.Neq{"refresh_token": ""})
	}
	if opts.LoginSourceID != 0 {
		cond = cond.And(builder.Eq{"login_source_id": opts.LoginSourceID})
	}
	return cond
}

func (opts FindExternalUserOptions) ToOrders() string {
	return util.IfZero(opts.OrderBy, "external_id")
}
