// Copyright 2021 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package auth

import (
	"context"

	audit_model "gitea.dev/models/audit"
	"gitea.dev/models/auth"
	"gitea.dev/models/db"
	user_model "gitea.dev/models/user"
	"gitea.dev/services/audit"
	"gitea.dev/services/auth/source/oauth2"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// CreateSource creates a AuthSource record in DB.
func CreateSource(ctx context.Context, source *auth.Source) error {
	if err := auth.CreateSource(ctx, source); err != nil {
		return err
	}

	audit.Record(ctx, audit_model.SystemAuthenticationSourceAdd, nil,
		"auth_source", source.Name, "auth_source_type", source.Type.String(), "is_active", source.IsActive)

	return nil
}

// UpdateSource updates a AuthSource record in DB.
func UpdateSource(ctx context.Context, source *auth.Source) error {
	if err := auth.UpdateSource(ctx, source); err != nil {
		return err
	}

	audit.Record(ctx, audit_model.SystemAuthenticationSourceUpdate, nil,
		"auth_source", source.Name, "auth_source_type", source.Type.String(), "is_active", source.IsActive)

	return nil
}

// DeleteSource deletes a AuthSource record in DB.
func DeleteSource(ctx context.Context, source *auth.Source) (err error) {
	ctx, span := tracer.Start(ctx, "auth_source_delete", trace.WithAttributes(
		attribute.Int64("auth_source_id", source.ID),
		attribute.Int64("auth_source_type", int64(source.Type)),
	))
	outcome := "failed"
	defer func() {
		span.SetAttributes(attribute.String("outcome", outcome))
		if outcome == "refused_in_use" {
			endSpan(span, nil)
			return
		}
		endSpan(span, err)
	}()

	count, err := db.GetEngine(ctx).Count(&user_model.User{LoginSource: source.ID})
	if err != nil {
		return err
	}
	span.SetAttributes(attribute.Int64("source_users_before", count))
	if count > 0 {
		outcome = "refused_in_use"
		return auth.ErrSourceInUse{
			ID: source.ID,
		}
	}

	count, err = db.GetEngine(ctx).Count(&user_model.ExternalLoginUser{LoginSourceID: source.ID})
	if err != nil {
		return err
	}
	span.SetAttributes(attribute.Int64("source_external_logins_before", count))
	if count > 0 {
		outcome = "refused_in_use"
		return auth.ErrSourceInUse{
			ID: source.ID,
		}
	}

	if registerableSource, ok := source.Cfg.(auth.RegisterableSource); ok {
		if err := registerableSource.UnregisterSource(); err != nil {
			return err
		}
	}

	if _, err = db.GetEngine(ctx).ID(source.ID).Delete(new(auth.Source)); err != nil {
		return err
	}

	left, err := db.GetEngine(ctx).ID(source.ID).Exist(new(auth.Source))
	if err != nil {
		return err
	}
	span.SetAttributes(
		attribute.Bool("auth_source_left", left),
		attribute.Bool("oauth2_provider_registered_after", oauth2.IsProviderRegistered(source.Name)),
	)

	audit.Record(ctx, audit_model.SystemAuthenticationSourceRemove, nil, "auth_source", source.Name)

	outcome = "deleted"
	return nil
}
