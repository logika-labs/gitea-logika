// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package migrations

import (
	"context"

	"gitea.dev/models/db"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/log"
	"gitea.dev/modules/structs"
	"gitea.dev/services/externalaccount"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// UpdateMigrationPosterID updates all migrated repositories' issues and comments posterID
func UpdateMigrationPosterID(ctx context.Context) error {
	for _, gitService := range structs.SupportedFullGitService {
		select {
		case <-ctx.Done():
			log.Warn("UpdateMigrationPosterID aborted before %s", gitService.Name())
			return db.ErrCancelledf("during UpdateMigrationPosterID before %s", gitService.Name())
		default:
		}
		if err := updateMigrationPosterIDByGitService(ctx, gitService); err != nil {
			log.Error("updateMigrationPosterIDByGitService failed: %v", err)
		}
	}
	return nil
}

func updateMigrationPosterIDByGitService(ctx context.Context, tp structs.GitServiceType) (err error) {
	provider := tp.Name()
	if len(provider) == 0 {
		return nil
	}
	ctx, span := tracer.Start(ctx, "migrate_poster_update", trace.WithAttributes(attribute.String("migrate_service", provider)))
	outcome := "done"
	var found, updated, failed int64
	var lastErr error
	defer func() {
		if outcome == "done" && failed > 0 {
			outcome = "partial"
		}
		span.SetAttributes(
			attribute.String("outcome", outcome),
			attribute.Int64("migrate_users_found", found),
			attribute.Int64("migrate_users_updated", updated),
			attribute.Int64("migrate_users_failed", failed),
		)
		spanErr := err
		if spanErr == nil {
			spanErr = lastErr
		}
		if spanErr != nil {
			span.RecordError(spanErr)
			span.SetStatus(codes.Error, spanErr.Error())
		}
		span.End()
	}()

	const batchSize = 100
	for page := 0; ; page++ {
		select {
		case <-ctx.Done():
			log.Warn("UpdateMigrationPosterIDByGitService(%s) cancelled", tp.Name())
			outcome = "cancelled"
			return nil
		default:
		}

		span.SetAttributes(attribute.Int64("migrate_page", int64(page)), attribute.Int64("migrate_per_page", batchSize))
		users, err := db.Find[user_model.ExternalLoginUser](ctx, user_model.FindExternalUserOptions{
			ListOptions: db.ListOptions{
				PageSize: batchSize,
				Page:     page,
			},
			Provider: provider,
			OrderBy:  "login_source_id ASC, external_id ASC",
		})
		if err != nil {
			outcome = "failed"
			return err
		}
		found += int64(len(users))

		for _, user := range users {
			select {
			case <-ctx.Done():
				log.Warn("UpdateMigrationPosterIDByGitService(%s) cancelled", tp.Name())
				outcome = "cancelled"
				return nil
			default:
			}
			externalUserID := user.ExternalID
			if err := externalaccount.UpdateMigrationsByType(ctx, tp, externalUserID, user.UserID); err != nil {
				failed++
				lastErr = err
				log.Error("UpdateMigrationsByType type %s external user id %v to local user id %v failed: %v", tp.Name(), user.ExternalID, user.UserID, err)
				continue
			}
			updated++
		}

		if len(users) < batchSize {
			break
		}
	}
	return nil
}
