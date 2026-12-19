// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package oauth2

import (
	"context"
	"strings"

	"gitea.dev/models/auth"
	"gitea.dev/models/db"
	"gitea.dev/modules/optional"

	"github.com/markbates/goth"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

func endSpan(span trace.Span, err error) {
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.End()
}

// gothProviderCount counts the providers goth has registered, apart from what registration reported
func gothProviderCount() int {
	gothRWMutex.RLock()
	defer gothRWMutex.RUnlock()
	return len(goth.GetProviders())
}

// IsProviderRegistered tells whether goth still has a provider registered under the name
func IsProviderRegistered(name string) bool {
	gothRWMutex.RLock()
	defer gothRWMutex.RUnlock()
	_, ok := goth.GetProviders()[name]
	return ok
}

// callbackRefusal names a callback the client caused (no sign-in in progress, a forged or stale state), "" for a failure of ours or the provider's
func callbackRefusal(err error) string {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "could not find a matching session"):
		return "refused_no_session"
	case msg == "state token mismatch":
		return "refused_state_mismatch"
	}
	return ""
}

// countOAuth2Sources counts the OAuth2 sources a listing should show, apart from the listing's own query
func countOAuth2Sources(ctx context.Context, isActive optional.Option[bool]) (int64, error) {
	sess := db.GetEngine(ctx).Where("`type` = ?", auth.OAuth2)
	if isActive.Has() {
		sess = sess.And("is_active = ?", isActive.Value())
	}
	return sess.Count(new(auth.Source))
}
