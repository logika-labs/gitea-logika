// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package secrets

import (
	"context"
	"errors"
	"strings"

	"gitea.dev/models/db"
	secret_model "gitea.dev/models/secret"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/services/secrets")

func CreateOrUpdateSecret(ctx context.Context, ownerID, repoID int64, name, data, description string) (_ *secret_model.Secret, created bool, err error) {
	ctx, span := tracer.Start(ctx, "secret_save", trace.WithAttributes(
		attribute.Int64("owner_id", ownerID),
		attribute.Int64("repo_id", repoID),
		attribute.Int64("secret_name_length", int64(len(name))),
		attribute.Int64("secret_data_length", int64(len(data))),
		attribute.Int64("secret_data_max_length", secret_model.SecretDataMaxLength),
	))
	outcome := "failed"
	var saved *secret_model.Secret
	defer func() {
		if saved != nil {
			stored := &secret_model.Secret{}
			if has, _ := db.GetEngine(ctx).ID(saved.ID).Get(stored); has {
				sameName, _ := db.GetEngine(ctx).Where("owner_id = ? AND repo_id = ? AND name = ?", stored.OwnerID, stored.RepoID, stored.Name).Count(new(secret_model.Secret))
				span.SetAttributes(
					attribute.Int64("secret_id", stored.ID),
					attribute.Int64("secret_owner_id_after", stored.OwnerID),
					attribute.Int64("secret_repo_id_after", stored.RepoID),
					attribute.Int64("secrets_with_name_after", sameName),
				)
			}
		}
		if outcome == "failed" && errors.Is(err, util.ErrInvalidArgument) {
			outcome = "refused_invalid"
		}
		span.SetAttributes(attribute.String("outcome", outcome))
		endSpan(span, util.Iif(strings.HasPrefix(outcome, "refused_"), nil, err))
	}()
	if err := ValidateName(name); err != nil {
		outcome = "refused_invalid_name"
		return nil, false, err
	}

	s, err := db.Find[secret_model.Secret](ctx, secret_model.FindSecretsOptions{
		OwnerID: ownerID,
		RepoID:  repoID,
		Name:    name,
	})
	if err != nil {
		return nil, false, err
	}
	span.SetAttributes(attribute.Bool("secret_existed_before", len(s) > 0))

	if len(s) == 0 {
		s, err := secret_model.InsertEncryptedSecret(ctx, ownerID, repoID, name, data, description)
		if err != nil {
			return nil, false, err
		}
		outcome, saved = "created", s
		return s, true, nil
	}

	if err := secret_model.UpdateSecret(ctx, s[0].ID, data, description); err != nil {
		return nil, false, err
	}

	outcome, saved = "updated", s[0]
	return s[0], false, nil
}

func DeleteSecretByID(ctx context.Context, ownerID, repoID, secretID int64) (*secret_model.Secret, error) {
	s, err := db.Find[secret_model.Secret](ctx, secret_model.FindSecretsOptions{
		OwnerID:  ownerID,
		RepoID:   repoID,
		SecretID: secretID,
	})
	return deleteFound(ctx, ownerID, repoID, "id", s, err)
}

func DeleteSecretByName(ctx context.Context, ownerID, repoID int64, name string) (*secret_model.Secret, error) {
	s, err := db.Find[secret_model.Secret](ctx, secret_model.FindSecretsOptions{
		OwnerID: ownerID,
		RepoID:  repoID,
		Name:    name,
	})
	return deleteFound(ctx, ownerID, repoID, "name", s, err)
}

// deleteFound deletes the one secret a lookup in the owner's or repository's scope found.
func deleteFound(ctx context.Context, ownerID, repoID int64, lookupBy string, s []*secret_model.Secret, err error) (_ *secret_model.Secret, retErr error) {
	ctx, span := tracer.Start(ctx, "secret_delete", trace.WithAttributes(
		attribute.Int64("owner_id", ownerID),
		attribute.Int64("repo_id", repoID),
		attribute.String("secret_lookup_by", lookupBy),
		attribute.Int64("secrets_found", int64(len(s))),
	))
	outcome := "failed"
	defer func() {
		span.SetAttributes(attribute.String("outcome", outcome))
		endSpan(span, util.Iif(outcome == "refused_not_found", nil, retErr))
	}()
	if err != nil {
		return nil, err
	}
	if len(s) != 1 {
		outcome = "refused_not_found"
		return nil, secret_model.ErrSecretNotFound{}
	}
	span.SetAttributes(
		attribute.Int64("secret_id", s[0].ID),
		attribute.Int64("secret_owner_id_after", s[0].OwnerID),
		attribute.Int64("secret_repo_id_after", s[0].RepoID),
	)
	if err := deleteSecret(ctx, s[0]); err != nil {
		return s[0], err
	}
	left, _ := db.GetEngine(ctx).ID(s[0].ID).Exist(new(secret_model.Secret))
	span.SetAttributes(attribute.Bool("secret_left", left))
	outcome = "deleted"
	return s[0], nil
}

func deleteSecret(ctx context.Context, s *secret_model.Secret) error {
	if _, err := db.DeleteByID[secret_model.Secret](ctx, s.ID); err != nil {
		return err
	}
	return nil
}

func endSpan(span trace.Span, err error) {
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.End()
}
