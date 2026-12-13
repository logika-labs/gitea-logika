// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package utils

import (
	actions_model "gitea.dev/models/actions"
	"gitea.dev/models/db"
	secret_model "gitea.dev/models/secret"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

func countOwnerActionsItems(ctx *context.APIContext, kind string, ownerID int64) int64 {
	var bean any = new(secret_model.Secret)
	if kind == "variable" {
		bean = new(actions_model.ActionVariable)
	}
	n, err := db.GetEngine(ctx).Where("owner_id = ? AND repo_id = 0", ownerID).Count(bean)
	if err != nil {
		return -1
	}
	return n
}

// StartActionsItemChange opens the event (api_actions_item_change) for a secret or a variable of a user or an organization (scope),
// with how many the owner holds before; RecordActionsItemsAfter adds how many it holds once the change was made.
func StartActionsItemChange(ctx *context.APIContext, event, scope string, ownerID int64, kind, action string) trace.Span {
	return StartAction(ctx, event,
		attribute.Int64("user_id", ctx.Doer.ID),
		attribute.String("actions_item_scope", scope),
		attribute.Int64("actions_item_owner_id", ownerID),
		attribute.String("actions_item_kind", kind),
		attribute.String("actions_item_action", action),
		attribute.Int64("actions_items_before", countOwnerActionsItems(ctx, kind, ownerID)))
}

func RecordActionsItemsAfter(ctx *context.APIContext, span trace.Span, ownerID int64, kind string) {
	span.SetAttributes(attribute.Int64("actions_items_after", countOwnerActionsItems(ctx, kind, ownerID)))
}
