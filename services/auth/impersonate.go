// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package auth

import (
	"context"
	"errors"
	"fmt"

	user_model "gitea.dev/models/user"
	"gitea.dev/modules/session"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

func ImpersonateUser(sess SessionStore, u *user_model.User) error {
	return ImpersonateUserContext(context.Background(), sess, u)
}

// ImpersonateUserContext is ImpersonateUser logging under the caller's request.
func ImpersonateUserContext(ctx context.Context, sess SessionStore, u *user_model.User) (err error) {
	impersonatorID, _ := sess.Get(session.KeyUID).(int64)
	alreadyImpersonating := sess.Get(session.KeyImpersonatorData) != nil
	_, span := tracer.Start(ctx, "auth_impersonate_start", trace.WithAttributes(
		attribute.Int64("user_id", u.ID),
		attribute.Int64("impersonator_id", impersonatorID),
		attribute.Bool("already_impersonating", alreadyImpersonating),
	))
	outcome := "failed"
	defer func() {
		if outcome == "started" {
			uidAfter, _ := sess.Get(session.KeyUID).(int64)
			span.SetAttributes(attribute.Int64("session_user_id_after", uidAfter))
		}
		span.SetAttributes(attribute.String("outcome", outcome))
		if outcome == "refused_already_impersonating" {
			endSpan(span, nil)
			return
		}
		endSpan(span, err)
	}()
	if alreadyImpersonating {
		outcome = "refused_already_impersonating"
		return errors.New("already impersonating a user")
	}
	// TODO: in the future, we need to process all sessions keys, but the session store doesn't have the ability to list keys
	// So we need to refactor all "Session.Get" to use consts, then we can enumerate the pre-defined keys.
	backupKeys := []string{session.KeyUID, session.KeyUserHasTwoFactorAuth}
	backup := map[string]any{}
	for _, key := range backupKeys {
		v := sess.Get(key)
		if v != nil {
			backup[key] = v
		}
	}
	err = sess.Set(session.KeyImpersonatorData, backup)
	if err != nil {
		return fmt.Errorf("set impersonator data: %w", err)
	}

	span.SetAttributes(attribute.Int64("signin_session_keys_left", int64(ClearSessionKeysForSignIn(sess))))
	data := map[string]any{}
	data[session.KeyUID] = u.ID
	data[session.KeyUserHasTwoFactorAuth] = true // since we are impersonating, we don't want to require 2FA for the impersonated user
	for k, v := range data {
		if err = sess.Set(k, v); err != nil {
			return fmt.Errorf("set session data: %w", err)
		}
	}
	if err = sess.Release(); err != nil {
		return err
	}
	outcome = "started"
	return nil
}

// ImpersonatorUserID returns the ID of the admin behind an impersonated
// session, or zero when the session is not impersonating anyone.
func ImpersonatorUserID(sess SessionStore) int64 {
	data, ok := sess.Get(session.KeyImpersonatorData).(map[string]any)
	if !ok {
		return 0
	}
	uid, _ := data[session.KeyUID].(int64)
	return uid
}

func ExitImpersonatedUser(sess SessionStore) (bool, error) {
	return ExitImpersonatedUserContext(context.Background(), sess)
}

// ExitImpersonatedUserContext is ExitImpersonatedUser logging under the caller's request.
func ExitImpersonatedUserContext(ctx context.Context, sess SessionStore) (_ bool, err error) {
	uidBefore, _ := sess.Get(session.KeyUID).(int64)
	_, span := tracer.Start(ctx, "auth_impersonate_exit", trace.WithAttributes(
		attribute.Int64("session_user_id_before", uidBefore),
	))
	outcome := "failed"
	defer func() {
		if outcome == "exited" {
			uidAfter, _ := sess.Get(session.KeyUID).(int64)
			span.SetAttributes(attribute.Int64("session_user_id_after", uidAfter))
		}
		span.SetAttributes(attribute.String("outcome", outcome))
		endSpan(span, err)
	}()
	impersonatorData, ok := sess.Get(session.KeyImpersonatorData).(map[string]any)
	if !ok {
		outcome = "skipped_not_impersonating"
		return false, nil
	}
	impersonatorID, _ := impersonatorData[session.KeyUID].(int64)
	span.SetAttributes(attribute.Int64("impersonator_id", impersonatorID))
	err = sess.Delete(session.KeyImpersonatorData)
	if err != nil {
		return false, fmt.Errorf("delete impersonator data: %w", err)
	}

	span.SetAttributes(attribute.Int64("signin_session_keys_left", int64(ClearSessionKeysForSignIn(sess))))
	for k, v := range impersonatorData {
		if err = sess.Set(k, v); err != nil {
			return false, fmt.Errorf("set impersonator data: %w", err)
		}
	}
	if err = sess.Release(); err != nil {
		return true, err
	}
	outcome = "exited"
	return true, nil
}
