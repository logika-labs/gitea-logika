// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package deploykey

import (
	"context"
	"strings"

	"gitea.dev/models/db"
	"gitea.dev/models/perm"
	"gitea.dev/modules/base"
	"gitea.dev/modules/logika"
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
func AddDeployKeyToken(ctx context.Context, repoID int64, name string, accessMode perm.AccessMode) (_ *DeployKey, err error) {
	ctx, span, done := startDeployKeyAdd(ctx, "token", repoID, name, accessMode)
	defer func() { done(err) }()
	key := &DeployKey{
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
		if err := db.Insert(ctx, key); err != nil {
			return key, err
		}
		span.SetAttributes(attribute.Int64("deploy_key_id", key.ID), attribute.Int("deploy_key_access_mode_stored", int(key.Mode)))
		return key, nil
	})
}

// RegenerateDeployKeyToken replaces the token value of an existing deploy token, keeping its name and access mode.
func RegenerateDeployKeyToken(ctx context.Context, repoID, keyID int64) (*DeployKey, error) {
	key, err := GetDeployKeyByID(ctx, repoID, keyID)
	if err != nil {
		return nil, err
	}
	if key.KeyType != KeyTypeToken {
		return nil, ErrDeployKeyNotExist{keyID, 0, repoID}
	}

	key.generateToken()
	_, err = db.GetEngine(ctx).ID(key.ID).Cols("token_hash", "fingerprint").NoAutoTime().Update(key)
	return key, err
}

// VerifyDeployKeyToken returns the deploy-key which the given plaintext token authenticates.
func VerifyDeployKeyToken(ctx context.Context, token string) (found *DeployKey, err error) {
	ctx, span := logika.Tracer.Start(ctx, "deploy_key_token_verify", trace.WithAttributes(
		attribute.Int("deploy_token_presented_length", len(token)),
		attribute.Bool("deploy_token_has_prefix", strings.HasPrefix(token, DeployTokenPrefix)),
	))
	outcome := "failed"
	defer func() {
		span.SetAttributes(attribute.String("outcome", outcome))
		if found != nil {
			span.SetAttributes(attribute.Int64("deploy_key_id", found.ID), attribute.Int64("repo_id", found.RepoID))
		}
		if outcome == "failed" {
			logika.Fail(span, err)
		}
		span.End()
	}()
	if !strings.HasPrefix(token, DeployTokenPrefix) { // spares a query for every password of a normal user
		outcome = "refused_not_a_deploy_token"
		return nil, ErrDeployKeyNotExist{}
	}

	key, exist, err := db.Get[DeployKey](ctx, builder.Eq{"token_hash": base.EncodeSha256(token), "key_type": KeyTypeToken})
	if err != nil {
		return nil, err
	} else if !exist {
		outcome = "refused_unknown_token"
		return nil, ErrDeployKeyNotExist{}
	}
	outcome = "verified"
	return key, nil
}
