// Copyright 2024 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package asymkey

import (
	"context"
	"fmt"

	asymkey_model "gitea.dev/models/asymkey"
	"gitea.dev/models/db"
	"gitea.dev/models/perm"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// AddPrincipalKey adds new principal to database and authorized_principals file.
func AddPrincipalKey(ctx context.Context, ownerID int64, content string, authSourceID int64) (_ *asymkey_model.PublicKey, err error) {
	ctx, span := tracer.Start(ctx, "ssh_principal_add", trace.WithAttributes(
		attribute.Int64("user_id", ownerID),
		attribute.Int64("auth_source_id", authSourceID),
	))
	outcome := "failed"
	defer func() {
		if outcome == "added" {
			same, _ := db.GetEngine(ctx).Where("content = ? AND type = ?", content, asymkey_model.KeyTypePrincipal).Count(new(asymkey_model.PublicKey))
			span.SetAttributes(attribute.Int64("principals_with_content_after", same))
		}
		span.SetAttributes(attribute.String("outcome", outcome))
		endSpan(span, util.Iif(outcome == "refused_duplicate", nil, err))
	}()
	key := &asymkey_model.PublicKey{
		OwnerID:       ownerID,
		Name:          content,
		Content:       content,
		Mode:          perm.AccessModeWrite,
		Type:          asymkey_model.KeyTypePrincipal,
		LoginSourceID: authSourceID,
	}

	if err := db.WithTx(ctx, func(ctx context.Context) error {
		// Principals cannot be duplicated.
		has, err := db.GetEngine(ctx).
			Where("content = ? AND type = ?", content, asymkey_model.KeyTypePrincipal).
			Get(new(asymkey_model.PublicKey))
		if err != nil {
			return err
		} else if has {
			outcome = "refused_duplicate"
			return asymkey_model.ErrKeyAlreadyExist{
				Content: content,
			}
		}

		if err = db.Insert(ctx, key); err != nil {
			return fmt.Errorf("addKey: %w", err)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	outcome = "added"

	return key, RewriteAllPrincipalKeys(ctx)
}
