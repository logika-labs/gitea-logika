// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package internal

import (
	"context"

	user_model "gitea.dev/models/user"
	"gitea.dev/modules/reqctx"
	"gitea.dev/modules/web/middleware"
)

// SignedUser returns the request's signed-in user, zero values when anonymous; inRequest is false outside a web or API request
func SignedUser(ctx context.Context) (id int64, isAdmin, inRequest bool) {
	inRequest = reqctx.GetRequestDataStore(ctx) != nil
	if u, ok := middleware.GetContextData(ctx)[middleware.ContextDataKeySignedUser].(*user_model.User); ok && u != nil {
		return u.ID, u.IsAdmin, inRequest
	}
	return 0, false, inRequest
}
