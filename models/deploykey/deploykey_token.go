// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package deploykey

import (
	"context"
	"strings"

	"gitea.dev/models/db"
	"gitea.dev/models/perm"
	"gitea.dev/modules/base"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"xorm.io/builder"
)

const (
	DeployTokenPrefix = "gdt_" // lets a secret scanner recognize a leaked token
	deployTokenLength = 43     // 256 bits of entropy over the 62 alphanumerical characters
)

func (key *DeployKey) generateToken() {
	key.Token = DeployTokenPrefix + util.CryptoRandomString(deployTokenLength)
	key.TokenHash = base.EncodeSha256(key.Token)
	key.Fingerprint = key.Token[:len(DeployTokenPrefix)+2] + "********" + key.Token[len(key.Token)-2:]
}

// AddDeployKeyToken adds a token that authenticates git HTTP requests for one repository.
// The plaintext token is only readable on the returned key.
func AddDeployKeyToken(ctx context.Context, repoID int64, name string, accessMode perm.AccessMode) (key *DeployKey, err error) {
	ctx, span := tracer.Start(ctx, "deploy_key_create", trace.WithAttributes(
		attribute.Int64("repo_id", repoID),
		attribute.String("deploy_key_kind", "token"),
		attribute.Int("deploy_key_mode_requested", int(accessMode)),
	))
	defer func() {
		if err == nil {
			span.SetAttributes(attribute.Int64("deploy_key_id", key.ID), attribute.Int("deploy_key_token_length", len(key.Token)))
			setStoredKeyAttrs(ctx, span, key.ID)
		}
		endOutcome(span, createOutcome(err), err)
	}()
	key = &DeployKey{
		RepoID:  repoID,
		KeyType: KeyTypeToken,
		Name:    name,
		Mode:    accessMode,
	}
	key.generateToken()

	return db.WithTx2(ctx, func(ctx context.Context) (*DeployKey, error) {
		if err := checkDeployKeyName(ctx, repoID, name); err != nil {
			return nil, err
		}
		return key, db.Insert(ctx, key)
	})
}

// RegenerateDeployKeyToken replaces the token value of an existing deploy token, keeping its name and access mode.
func RegenerateDeployKeyToken(ctx context.Context, repoID, keyID int64) (key *DeployKey, err error) {
	ctx, span := tracer.Start(ctx, "deploy_key_token_regenerate", trace.WithAttributes(
		attribute.Int64("repo_id", repoID),
		attribute.Int64("deploy_key_id", keyID),
	))
	outcome := "failed"
	defer func() { endOutcome(span, outcome, err) }()
	key, err = GetDeployKeyByID(ctx, repoID, keyID)
	if err != nil {
		if IsErrDeployKeyNotExist(err) {
			outcome = "refused_not_found"
		}
		return nil, err
	}
	if key.KeyType != KeyTypeToken {
		outcome = "refused_not_token"
		return nil, ErrDeployKeyNotExist{keyID, 0, repoID}
	}
	hashBefore := key.TokenHash

	key.generateToken()
	rows, err := db.GetEngine(ctx).ID(key.ID).Cols("token_hash", "fingerprint").NoAutoTime().Update(key)
	if err == nil {
		stored, _, _ := db.Get[DeployKey](ctx, builder.Eq{"id": key.ID})
		span.SetAttributes(
			attribute.Int64("rows_updated", rows),
			attribute.Int("deploy_key_token_length", len(key.Token)),
		)
		if stored != nil {
			span.SetAttributes(
				attribute.Bool("deploy_key_token_hash_changed", stored.TokenHash != hashBefore),
				attribute.Bool("deploy_key_token_hash_stored_matches", stored.TokenHash == base.EncodeSha256(key.Token)),
			)
		}
		outcome = "regenerated"
	}
	return key, err
}

// VerifyDeployKeyToken returns the deploy-key which the given plaintext token authenticates.
func VerifyDeployKeyToken(ctx context.Context, token string) (key *DeployKey, err error) {
	ctx, span := tracer.Start(ctx, "deploy_key_token_auth", trace.WithAttributes(
		attribute.Int("token_length", len(token)),
	))
	outcome := "failed"
	defer func() { endOutcome(span, outcome, err) }()
	if !strings.HasPrefix(token, DeployTokenPrefix) { // spares a query for every password of a normal user
		outcome = "refused_no_prefix"
		return nil, ErrDeployKeyNotExist{}
	}

	key, exist, err := db.Get[DeployKey](ctx, builder.Eq{"token_hash": base.EncodeSha256(token), "key_type": KeyTypeToken})
	if err != nil {
		return nil, err
	} else if !exist {
		outcome = "refused_unknown"
		return nil, ErrDeployKeyNotExist{}
	}
	span.SetAttributes(
		attribute.Int64("deploy_key_id", key.ID),
		attribute.Int64("deploy_key_repo_id", key.RepoID),
		attribute.Int("deploy_key_mode", int(key.Mode)),
		attribute.Int("deploy_key_type_after", int(key.KeyType)),
		attribute.Bool("deploy_key_token_hash_stored_matches", key.TokenHash == base.EncodeSha256(token)),
	)
	outcome = "matched"
	return key, nil
}
