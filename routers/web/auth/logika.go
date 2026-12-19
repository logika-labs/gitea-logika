// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package auth

import (
	"strings"

	"gitea.dev/modules/session"
	"gitea.dev/services/context"
)

// sessionUserID is the user the session is signed in as, 0 when none.
func sessionUserID(ctx *context.Context) int64 {
	uid, _ := ctx.Session.Get(session.KeyUID).(int64)
	return uid
}

// loginNameKind tells an email login from a user name one without logging either.
func loginNameKind(name string) string {
	switch {
	case strings.TrimSpace(name) == "":
		return "empty"
	case strings.Contains(name, "@"):
		return "email"
	default:
		return "name"
	}
}
