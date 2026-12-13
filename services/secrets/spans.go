// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package secrets

import (
	"context"
	"errors"

	"gitea.dev/models/db"
	secret_model "gitea.dev/models/secret"
	"gitea.dev/modules/logika"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

func finishSpan(span trace.Span, okOutcome string, err error) {
	outcome := okOutcome
	if err != nil {
		switch {
		case errors.Is(err, util.ErrNotExist):
			outcome = "refused_not_found"
		case errors.Is(err, util.ErrInvalidArgument):
			outcome = "refused_invalid"
		default:
			outcome = "error"
			logika.Fail(span, err)
		}
	}
	span.SetAttributes(attribute.String("outcome", outcome))
	span.End()
}

func secretRows(ctx context.Context, ownerID, repoID int64, name string) (int, bool) {
	rows, err := db.Find[secret_model.Secret](ctx, secret_model.FindSecretsOptions{OwnerID: ownerID, RepoID: repoID, Name: name})
	return len(rows), err == nil
}

// CreateOrUpdateSecret stores a secret in its owner's or repository's scope; true when it was created.
func CreateOrUpdateSecret(ctx context.Context, ownerID, repoID int64, name, data, description string) (s *secret_model.Secret, created bool, err error) {
	ctx, span := logika.Tracer.Start(ctx, "secret_save", trace.WithAttributes(
		attribute.Int64("secret_owner_id", ownerID),
		attribute.Int64("secret_repo_id", repoID),
		attribute.String("secret_name", name),
		attribute.Int("secret_data_length", len(data)),
		attribute.Int("secret_description_length", len(description)),
	))
	defer func() {
		if err == nil {
			if rows, ok := secretRows(ctx, ownerID, repoID, name); ok {
				span.SetAttributes(attribute.Int("secret_rows_after", rows))
			}
		}
		okOutcome := "updated"
		if created {
			okOutcome = "created"
		}
		finishSpan(span, okOutcome, err)
	}()
	return createOrUpdateSecret(ctx, ownerID, repoID, name, data, description)
}

// DeleteSecretByID deletes a secret in the owner's or repository's scope.
func DeleteSecretByID(ctx context.Context, ownerID, repoID, secretID int64) (s *secret_model.Secret, err error) {
	ctx, span := logika.Tracer.Start(ctx, "secret_delete", trace.WithAttributes(
		attribute.Int64("secret_owner_id", ownerID),
		attribute.Int64("secret_repo_id", repoID),
		attribute.Int64("secret_id", secretID),
	))
	defer func() {
		if err == nil {
			rows, countErr := db.GetEngine(ctx).ID(secretID).Count(new(secret_model.Secret))
			if countErr == nil {
				span.SetAttributes(attribute.Int64("secret_rows_after", rows))
			}
		}
		finishSpan(span, "deleted", err)
	}()
	return deleteSecretByID(ctx, ownerID, repoID, secretID)
}

// DeleteSecretByName deletes a secret in the owner's or repository's scope.
func DeleteSecretByName(ctx context.Context, ownerID, repoID int64, name string) (s *secret_model.Secret, err error) {
	ctx, span := logika.Tracer.Start(ctx, "secret_delete", trace.WithAttributes(
		attribute.Int64("secret_owner_id", ownerID),
		attribute.Int64("secret_repo_id", repoID),
		attribute.String("secret_name", name),
	))
	defer func() {
		if err == nil {
			if rows, ok := secretRows(ctx, ownerID, repoID, name); ok {
				span.SetAttributes(attribute.Int64("secret_rows_after", int64(rows)))
			}
		}
		finishSpan(span, "deleted", err)
	}()
	return deleteSecretByName(ctx, ownerID, repoID, name)
}
