// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package setting

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"

	user_model "gitea.dev/models/user"
	"gitea.dev/routers/web/webop"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
)

// startUserSettingsOp opens the event of a change the signed-in user makes to their own settings.
func startUserSettingsOp(ctx *context.Context, action string) *webop.Op {
	return webop.StartWebOp(ctx, "web_user_settings_change",
		attribute.String("user_settings_action", action),
		attribute.Int64("actor_id", ctx.Doer.ID),
	)
}

// startSettingsPage opens the event of a settings page the actor's disabled features may hide.
func startSettingsPage(ctx *context.Context, page string) *webop.Op {
	return webop.StartWebOp(ctx, "web_settings_page",
		attribute.String("settings_page", page),
		attribute.Int64("actor_id", ctx.Doer.ID),
		actorDisabledFeatures(ctx),
	)
}

// actorDisabledFeatures is the set of user features disabled for the actor's login type, sorted.
func actorDisabledFeatures(ctx *context.Context) attribute.KeyValue {
	features := user_model.DisabledFeaturesWithLoginType(ctx.Doer).Values()
	slices.Sort(features)
	return attribute.StringSlice("actor_disabled_features", features)
}

// shortFingerprint names a public value by a short hash, enough to tell two apart.
func shortFingerprint(s string) string {
	if s == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:6])
}
