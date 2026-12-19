// Copyright 2020 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package user

import (
	"context"
	"fmt"
	"strings"

	"gitea.dev/models/db"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"xorm.io/builder"
)

// ErrUserRedirectNotExist represents a "UserRedirectNotExist" kind of error.
type ErrUserRedirectNotExist struct {
	Name string
}

// IsErrUserRedirectNotExist check if an error is an ErrUserRedirectNotExist.
func IsErrUserRedirectNotExist(err error) bool {
	_, ok := err.(ErrUserRedirectNotExist)
	return ok
}

func (err ErrUserRedirectNotExist) Error() string {
	return fmt.Sprintf("user redirect does not exist [name: %s]", err.Name)
}

func (err ErrUserRedirectNotExist) Unwrap() error {
	return util.ErrNotExist
}

// Redirect represents that a user name should be redirected to another
type Redirect struct {
	ID             int64  `xorm:"pk autoincr"`
	LowerName      string `xorm:"UNIQUE(s) INDEX NOT NULL"`
	RedirectUserID int64  // userID to redirect to
}

// TableName provides the real table name
func (Redirect) TableName() string {
	return "user_redirect"
}

func init() {
	db.RegisterModel(new(Redirect))
}

// LookupUserRedirect look up userID if a user has a redirect name
func LookupUserRedirect(ctx context.Context, userName string) (int64, error) {
	userName = strings.ToLower(userName)
	redirect, has, err := db.Get[Redirect](ctx, builder.Eq{"lower_name": userName})
	if err != nil {
		return 0, err
	} else if !has {
		return 0, ErrUserRedirectNotExist{Name: userName}
	}
	return redirect.RedirectUserID, nil
}

// NewUserRedirect create a new user redirect
func NewUserRedirect(ctx context.Context, ID int64, oldUserName, newUserName string) (err error) {
	ctx, span := tracer.Start(ctx, "user_redirect_create", trace.WithAttributes(
		attribute.Int64("user_id", ID),
		attribute.Bool("user_name_changed", !strings.EqualFold(oldUserName, newUserName)),
	))
	defer func() { endSpan(span, err) }()
	oldUserName = strings.ToLower(oldUserName)
	newUserName = strings.ToLower(newUserName)

	if err := DeleteUserRedirect(ctx, oldUserName); err != nil {
		return err
	}

	if err := DeleteUserRedirect(ctx, newUserName); err != nil {
		return err
	}

	if err := db.Insert(ctx, &Redirect{
		LowerName:      oldUserName,
		RedirectUserID: ID,
	}); err != nil {
		return err
	}
	var oldTo []*Redirect
	if err := db.GetEngine(ctx).Where(builder.Eq{"lower_name": oldUserName}).Find(&oldTo); err != nil {
		return err
	}
	newRows, err := db.GetEngine(ctx).Where(builder.Eq{"lower_name": newUserName}).Count(new(Redirect))
	if err != nil {
		return err
	}
	toUser := int64(0)
	if len(oldTo) == 1 {
		toUser = oldTo[0].RedirectUserID
	}
	span.SetAttributes(
		attribute.Int64("redirect_rows_old_name", int64(len(oldTo))),
		attribute.Int64("redirect_old_name_user_id", toUser),
		attribute.Int64("redirect_rows_new_name", newRows),
	)
	return nil
}

// DeleteUserRedirect delete any redirect from the specified user name to
// anything else
func DeleteUserRedirect(ctx context.Context, userName string) (err error) {
	ctx, span := tracer.Start(ctx, "user_redirect_delete", trace.WithAttributes(
		attribute.Int("user_name_length", len(userName)),
	))
	defer func() { endSpan(span, err) }()
	userName = strings.ToLower(userName)
	before, err := db.GetEngine(ctx).Count(new(Redirect))
	if err != nil {
		return err
	}
	n, err := db.GetEngine(ctx).Delete(&Redirect{LowerName: userName})
	if err != nil {
		return err
	}
	span.SetAttributes(attribute.Int64("redirect_rows_before", before), attribute.Int64("rows_deleted", n))
	return nil
}
