// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package mirror

import (
	"context"
	"errors"

	"gitea.dev/models/db"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/modules/logika"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// SyncPullMirror fetches a pull mirror's remote into its repository; false when the sync did not complete.
func SyncPullMirror(ctx context.Context, repoID int64) (ok bool) {
	ctx, span := logika.Tracer.Start(ctx, "mirror_pull_sync", trace.WithAttributes(attribute.Int64("repo_id", repoID)))
	defer func() {
		outcome := "synced"
		if !ok {
			outcome = "failed"
			logika.Fail(span, errors.New("pull mirror sync did not complete"))
		}
		span.SetAttributes(attribute.String("outcome", outcome))
		span.End()
	}()
	return syncPullMirror(ctx, repoID)
}

// SyncPushMirror pushes a repository to its push mirror's remote; false when the sync did not complete.
func SyncPushMirror(ctx context.Context, mirrorID int64) (ok bool) {
	ctx, span := logika.Tracer.Start(ctx, "mirror_push_sync", trace.WithAttributes(attribute.Int64("push_mirror_id", mirrorID)))
	defer func() {
		outcome := "synced"
		if !ok {
			outcome = "failed"
			failure := errors.New("push mirror sync did not complete")
			if m, exist, err := db.GetByID[repo_model.PushMirror](ctx, mirrorID); err == nil && exist {
				span.SetAttributes(attribute.Int64("repo_id", m.RepoID))
				if m.LastError != "" {
					failure = errors.New("push mirror sync failed: " + m.LastError)
				}
			}
			logika.Fail(span, failure)
		}
		span.SetAttributes(attribute.String("outcome", outcome))
		span.End()
	}()
	return syncPushMirror(ctx, mirrorID)
}
