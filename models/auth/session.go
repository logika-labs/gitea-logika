// Copyright 2020 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package auth

import (
	"context"
	"fmt"

	"gitea.dev/models/db"
	"gitea.dev/modules/timeutil"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"xorm.io/builder"
)

// Session represents a session compatible for go-chi session
type Session struct {
	Key    string             `xorm:"pk CHAR(16)"` // has to be Key to match with go-chi/session
	Data   []byte             `xorm:"BLOB"`        // on MySQL this has a maximum size of 64Kb - this may need to be increased
	Expiry timeutil.TimeStamp // has to be Expiry to match with go-chi/session
}

func init() {
	db.RegisterModel(new(Session))
}

// UpdateSession updates the session with provided id
func UpdateSession(ctx context.Context, key string, data []byte) error {
	_, err := db.GetEngine(ctx).ID(key).Update(&Session{
		Data:   data,
		Expiry: timeutil.TimeStampNow(),
	})
	return err
}

// ReadSession reads the data for the provided session
func ReadSession(ctx context.Context, key string) (*Session, error) {
	return db.WithTx2(ctx, func(ctx context.Context) (*Session, error) {
		session, exist, err := db.Get[Session](ctx, builder.Eq{"`key`": key})
		if err != nil {
			return nil, err
		} else if !exist {
			session = &Session{
				Key:    key,
				Expiry: timeutil.TimeStampNow(),
			}
			if err := db.Insert(ctx, session); err != nil {
				return nil, err
			}
		}

		return session, nil
	})
}

// ExistSession checks if a session exists
func ExistSession(ctx context.Context, key string) (bool, error) {
	return db.Exist[Session](ctx, builder.Eq{"`key`": key})
}

// DestroySession destroys a session
func DestroySession(ctx context.Context, key string) (err error) {
	ctx, span := tracer.Start(ctx, "session_destroy", trace.WithAttributes(
		attribute.Int64("session_key_length", int64(len(key))),
	))
	defer func() { endSpan(span, err) }()
	rows, err := db.GetEngine(ctx).Delete(&Session{
		Key: key,
	})
	if err != nil {
		return err
	}
	left, err := db.GetEngine(ctx).Where(builder.Eq{"`key`": key}).Count(&Session{})
	span.SetAttributes(
		attribute.Int64("rows_deleted", rows),
		attribute.Int64("session_rows_left", left),
	)
	return err
}

// RegenerateSession regenerates a session from the old id
func RegenerateSession(ctx context.Context, oldKey, newKey string) (_ *Session, err error) {
	ctx, span := tracer.Start(ctx, "session_regenerate", trace.WithAttributes(
		attribute.Int64("session_key_length", int64(len(newKey))),
		attribute.Bool("session_key_changed", oldKey != newKey),
	))
	defer func() { endSpan(span, err) }()
	return db.WithTx2(ctx, func(ctx context.Context) (*Session, error) {
		if has, err := db.Exist[Session](ctx, builder.Eq{"`key`": newKey}); err != nil {
			return nil, err
		} else if has {
			return nil, fmt.Errorf("session Key: %s already exists", newKey)
		}

		has, err := db.Exist[Session](ctx, builder.Eq{"`key`": oldKey})
		if err != nil {
			return nil, err
		}
		span.SetAttributes(attribute.Bool("session_old_existed", has))
		if !has {
			if err := db.Insert(ctx, &Session{
				Key:    oldKey,
				Expiry: timeutil.TimeStampNow(),
			}); err != nil {
				return nil, err
			}
		}

		if _, err := db.Exec(ctx, "UPDATE `session` SET `key` = ? WHERE `key`=?", newKey, oldKey); err != nil {
			return nil, err
		}

		s, _, err := db.Get[Session](ctx, builder.Eq{"`key`": newKey})
		if err != nil {
			// is not exist, it should be impossible
			return nil, err
		}
		oldLeft, err := db.GetEngine(ctx).Where(builder.Eq{"`key`": oldKey}).Count(&Session{})
		if err != nil {
			return nil, err
		}
		span.SetAttributes(
			attribute.Bool("session_new_found", s != nil),
			attribute.Int64("session_old_rows_left", oldLeft),
		)

		return s, nil
	})
}

// CountSessions returns the number of sessions
func CountSessions(ctx context.Context) (int64, error) {
	return db.GetEngine(ctx).Count(&Session{})
}

// CleanupSessions cleans up expired sessions
func CleanupSessions(ctx context.Context, maxLifetime int64) (err error) {
	ctx, span := tracer.Start(ctx, "session_cleanup", trace.WithAttributes(
		attribute.Int64("session_max_lifetime_seconds", maxLifetime),
	))
	defer func() { endSpan(span, err) }()
	cutoff := timeutil.TimeStampNow().Add(-maxLifetime)
	rows, err := db.GetEngine(ctx).Where("expiry <= ?", cutoff).Delete(&Session{})
	if err != nil {
		return err
	}
	left, err := db.GetEngine(ctx).Where("expiry <= ?", cutoff).Count(&Session{})
	span.SetAttributes(
		attribute.Int64("rows_deleted", rows),
		attribute.Int64("session_expired_rows_left", left),
	)
	return err
}
