// Copyright 2021 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package asymkey

import (
	"context"
	"strings"

	asymkey_model "gitea.dev/models/asymkey"
	audit_model "gitea.dev/models/audit"
	"gitea.dev/models/db"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/util"
	"gitea.dev/services/audit"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// DeletePublicKey deletes SSH key information both in database and authorized_keys file.
func DeletePublicKey(ctx context.Context, doer *user_model.User, id int64) (err error) {
	ctx, span := tracer.Start(ctx, "ssh_key_delete", trace.WithAttributes(
		attribute.Int64("actor_id", doer.ID),
		attribute.Bool("actor_is_admin", doer.IsAdmin),
		attribute.Int64("public_key_id", id),
	))
	outcome := "failed"
	defer func() {
		if outcome == "deleted" {
			left, _ := db.GetEngine(ctx).ID(id).Exist(new(asymkey_model.PublicKey))
			span.SetAttributes(attribute.Bool("ssh_key_left", left))
		}
		span.SetAttributes(attribute.String("outcome", outcome))
		endSpan(span, util.Iif(strings.HasPrefix(outcome, "refused_"), nil, err))
	}()
	key, err := asymkey_model.GetPublicKeyByID(ctx, id)
	if err != nil {
		if asymkey_model.IsErrKeyNotExist(err) {
			outcome = "refused_not_found"
		}
		return err
	}
	span.SetAttributes(attribute.Int64("ssh_key_owner_id", key.OwnerID), attribute.Int64("ssh_key_type", int64(key.Type)))

	// Check if user has access to delete this key.
	if !doer.IsAdmin && doer.ID != key.OwnerID {
		outcome = "refused_access_denied"
		return asymkey_model.ErrKeyAccessDenied{
			UserID: doer.ID,
			KeyID:  key.ID,
			Note:   "public",
		}
	}

	if _, err = db.DeleteByID[asymkey_model.PublicKey](ctx, id); err != nil {
		return err
	}
	outcome = "deleted"

	owner := audit.ScopeFromUserID(ctx, key.OwnerID)

	if key.Type == asymkey_model.KeyTypePrincipal {
		audit.Record(ctx, audit_model.UserKeyPrincipalRemove, owner, "key", key.Name)

		return RewriteAllPrincipalKeys(ctx)
	}

	audit.Record(ctx, audit_model.UserKeySSHRemove, owner, "fingerprint", key.Fingerprint)

	return RewriteAllPublicKeys(ctx)
}
