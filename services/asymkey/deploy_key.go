// Copyright 2021 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package asymkey

import (
	"context"
	"fmt"

	asymkey_model "gitea.dev/models/asymkey"
	audit_model "gitea.dev/models/audit"
	"gitea.dev/models/db"
	deploykey_model "gitea.dev/models/deploykey"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/modules/util"
	"gitea.dev/services/audit"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// DeleteRepoDeployKeys deletes all deploy keys of a repository. permissions check should be done outside
func DeleteRepoDeployKeys(ctx context.Context, repoID int64) (_ int, err error) {
	ctx, span := tracer.Start(ctx, "deploy_keys_delete_all", trace.WithAttributes(
		attribute.Int64("repo_id", repoID),
	))
	outcome := "failed"
	defer func() {
		if outcome == "deleted" {
			left, _ := db.GetEngine(ctx).Where("repo_id = ?", repoID).Count(new(deploykey_model.DeployKey))
			span.SetAttributes(attribute.Int64("deploy_keys_left", left))
		}
		span.SetAttributes(attribute.String("outcome", outcome))
		endSpan(span, err)
	}()
	deployKeys, err := db.Find[deploykey_model.DeployKey](ctx, deploykey_model.ListDeployKeysOptions{RepoID: repoID})
	if err != nil {
		return 0, fmt.Errorf("listDeployKeys: %w", err)
	}
	span.SetAttributes(attribute.Int64("deploy_keys_found", int64(len(deployKeys))))

	for _, dKey := range deployKeys {
		if err := deleteDeployKeyFromDB(ctx, dKey); err != nil {
			return 0, fmt.Errorf("deleteDeployKeys: %w", err)
		}
	}
	outcome = "deleted"
	return len(deployKeys), nil
}

// deleteDeployKeyFromDB delete deploy keys from database
func deleteDeployKeyFromDB(ctx context.Context, key *deploykey_model.DeployKey) error {
	if _, err := db.DeleteByID[deploykey_model.DeployKey](ctx, key.ID); err != nil {
		return fmt.Errorf("delete deploy key [%d]: %w", key.ID, err)
	}

	if key.KeyType == deploykey_model.KeyTypeToken { // a token has no public key to clean up
		return nil
	}

	// Check if this is the last reference to same key content.
	has, err := deploykey_model.IsDeployKeyExistByPublicKeyID(ctx, key.KeyID)
	if err != nil {
		return err
	} else if !has {
		if _, err = db.DeleteByID[asymkey_model.PublicKey](ctx, key.KeyID); err != nil {
			return err
		}
	}

	return nil
}

// DeleteDeployKey deletes deploy key from its repository authorized_keys file if needed,
// and returns the key it deleted. Permissions check should be done outside.
func DeleteDeployKey(ctx context.Context, repo *repo_model.Repository, id int64) (_ *deploykey_model.DeployKey, err error) {
	ctx, span := tracer.Start(ctx, "deploy_key_delete", trace.WithAttributes(
		attribute.Int64("repo_id", repo.ID),
		attribute.Int64("deploy_key_id", id),
	))
	outcome := "failed"
	var deleted *deploykey_model.DeployKey
	defer func() {
		if outcome == "deleted" {
			keyLeft, _ := db.GetEngine(ctx).ID(id).Exist(new(deploykey_model.DeployKey))
			attrs := []attribute.KeyValue{
				attribute.Bool("deploy_key_left", keyLeft),
				attribute.Int64("deploy_key_repo_id", deleted.RepoID),
				attribute.Bool("deploy_key_is_token", deleted.KeyType == deploykey_model.KeyTypeToken),
			}
			if deleted.KeyType != deploykey_model.KeyTypeToken {
				pubLeft, _ := db.GetEngine(ctx).ID(deleted.KeyID).Exist(new(asymkey_model.PublicKey))
				refsLeft, _ := db.GetEngine(ctx).Where("key_id = ?", deleted.KeyID).Count(new(deploykey_model.DeployKey))
				attrs = append(attrs, attribute.Bool("public_key_left", pubLeft), attribute.Int64("public_key_refs_left", refsLeft))
			}
			span.SetAttributes(attrs...)
		}
		span.SetAttributes(attribute.String("outcome", outcome))
		endSpan(span, util.Iif(outcome == "refused_not_found", nil, err))
	}()
	deleted, err = db.WithTx2(ctx, func(ctx context.Context) (*deploykey_model.DeployKey, error) {
		key, err := deploykey_model.GetDeployKeyByID(ctx, repo.ID, id)
		if err != nil {
			return nil, err
		}
		return key, deleteDeployKeyFromDB(ctx, key)
	})
	if err != nil {
		if deploykey_model.IsErrDeployKeyNotExist(err) {
			outcome = "refused_not_found"
		}
		return nil, err
	}
	outcome = "deleted"

	audit.Record(ctx, audit_model.RepositoryDeployKeyRemove, repo, "deploy_key", deleted.Name)

	if deleted.KeyType == deploykey_model.KeyTypeToken {
		return deleted, nil // a token never appears in the authorized_keys file
	}

	return deleted, RewriteAllPublicKeys(ctx)
}
