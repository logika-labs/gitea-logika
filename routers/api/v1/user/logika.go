// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package user

import (
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
)

// listAttrs is what a list answered beside whom it was for; the counts come from the rows returned, not from the query that chose them.
func listAttrs(ctx *context.APIContext, userID int64, pageSize, returned int, total int64, otherOwner, private int) []attribute.KeyValue {
	return []attribute.KeyValue{
		attribute.Int64("user_id", userID),
		attribute.Bool("is_signed_in", ctx.IsSigned),
		attribute.Bool("actor_is_admin", ctx.Doer != nil && ctx.Doer.IsAdmin),
		attribute.Bool("token_public_only", ctx.PublicOnly),
		attribute.Int("list_page_size", pageSize),
		attribute.Int("list_returned", returned),
		attribute.Int64("list_total", total),
		attribute.Int("list_other_owner_returned", otherOwner),
		attribute.Int("list_private_returned", private),
	}
}
