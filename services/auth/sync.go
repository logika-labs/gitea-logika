// Copyright 2021 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package auth

import (
	"context"

	"gitea.dev/models/auth"
	"gitea.dev/models/db"
	"gitea.dev/modules/log"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// SyncExternalUsers is used to synchronize users with external authorization source
func SyncExternalUsers(ctx context.Context, updateExisting bool) (err error) {
	log.Trace("Doing: SyncExternalUsers")
	ctx, span := tracer.Start(ctx, "auth_external_sync", trace.WithAttributes(
		attribute.Bool("update_existing", updateExisting),
	))
	outcome := "failed"
	sourcesTotal, sourcesSyncable, sourcesSynced := 0, 0, 0
	defer func() {
		span.SetAttributes(
			attribute.String("outcome", outcome),
			attribute.Int64("sources_total", int64(sourcesTotal)),
			attribute.Int64("sources_syncable", int64(sourcesSyncable)),
			attribute.Int64("sources_synced", int64(sourcesSynced)),
		)
		endSpan(span, err)
	}()

	ls, err := db.Find[auth.Source](ctx, auth.FindSourcesOptions{})
	if err != nil {
		log.Error("SyncExternalUsers: %v", err)
		return err
	}
	sourcesTotal = len(ls)

	for _, s := range ls {
		if !s.IsActive || !s.IsSyncEnabled {
			continue
		}
		select {
		case <-ctx.Done():
			log.Warn("SyncExternalUsers: Cancelled before update of %s", s.Name)
			outcome = "cancelled"
			return db.ErrCancelledf("Before update of %s", s.Name)
		default:
		}

		if syncable, ok := s.Cfg.(SynchronizableSource); ok {
			sourcesSyncable++
			err := syncable.Sync(ctx, updateExisting)
			if err != nil {
				return err
			}
			sourcesSynced++
		}
	}
	outcome = "done"
	return nil
}
