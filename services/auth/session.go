// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package auth

import (
	"net/http"

	user_model "gitea.dev/models/user"
	"gitea.dev/modules/log"
	"gitea.dev/modules/session"

	"go.opentelemetry.io/otel/attribute"
)

// Ensure the struct implements the interface.
var (
	_ Method = &Session{}
)

// Session checks if there is a user uid stored in the session and returns the user
// object for that uid.
type Session struct{}

// Name represents the name of auth method
func (s *Session) Name() string {
	return "session"
}

// Verify checks if there is a user uid stored in the session and returns the user
// object for that uid.
// Returns nil if there is no user uid stored in the session.
func (s *Session) Verify(req *http.Request, w http.ResponseWriter, store DataStore, sess SessionStore) (*user_model.User, error) {
	if sess == nil {
		return nil, nil //nolint:nilnil // the auth method is not applicable
	}

	// Get session user ID
	uid, ok := sess.Get(session.KeyUID).(int64)
	if !ok {
		return nil, nil //nolint:nilnil // the auth method is not applicable
	}
	noteAuth(store, attribute.Int64("session_user_id_before", uid))

	// Get user object
	user, err := user_model.GetUserByID(req.Context(), uid)
	if err != nil {
		if !user_model.IsErrUserNotExist(err) {
			log.Error("GetUserByID: %v", err)
			// Return the err as-is to keep current signed-in session, in case the err is something like context.Canceled. Otherwise non-existing user (nil, nil) will make the caller clear the signed-in session.
			return nil, err
		}
		noteAuth(store, attribute.String("auth_refusal", "session_user_not_found"))
		return nil, nil //nolint:nilnil // the auth method is not applicable
	}

	// sessions can't be enumerated per user, so one opened before a conversion to bot is rejected here
	if !user.IsIndividual() {
		log.Trace("Session Authorization: user %-v is not an individual, ignoring the session", user)
		noteAuth(store, attribute.String("auth_refusal", "user_not_individual"))
		return nil, nil //nolint:nilnil // the auth method is not applicable
	}

	log.Trace("Session Authorization: Logged in user %-v", user)
	noteAuth(store, attribute.String("credential_kind", "session"))
	return user, nil
}

// ClearSessionKeysForSignIn drops the keys of an unfinished sign-in and returns how many are still set after
func ClearSessionKeysForSignIn(sess SessionStore) (keysLeft int) {
	keys := []string{
		"openid_verified_uri",
		"openid_signin_remember",
		"openid_determined_email",
		"openid_determined_username",
		"twofaUid",
		"twofaRemember",
		"webauthnAssertion",
		"linkAccount",
		"linkAccountData",
		"openidPendingURI",
	}
	for _, key := range keys {
		_ = sess.Delete(key) // a failed delete shows in the count below
	}
	for _, key := range keys {
		if sess.Get(key) != nil {
			keysLeft++
		}
	}
	return keysLeft
}
