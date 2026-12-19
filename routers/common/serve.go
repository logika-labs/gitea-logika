// Copyright 2021 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package common

import (
	"path"
	"time"

	repo_model "gitea.dev/models/repo"
	"gitea.dev/modules/git"
	"gitea.dev/modules/httpcache"
	"gitea.dev/modules/httplib"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/structs"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// ServeBlob download a git.Blob
func ServeBlob(ctx *context.Base, repo *repo_model.Repository, filePath string, blob *git.Blob, lastModified *time.Time) (err error) {
	_, span := tracer.Start(ctx, "blob_serve", trace.WithAttributes(attribute.Int64("repo_id", repo.ID), attribute.Bool("repo_is_private", repo.IsPrivate)))
	outcome := "failed"
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.SetAttributes(attribute.String("outcome", outcome))
		span.End()
	}()

	if httpcache.HandleGenericETagPrivateCache(ctx.Req, ctx.Resp, `"`+blob.ID.String()+`"`, lastModified) {
		outcome = "not_modified"
		return nil
	}

	if err := repo.LoadOwner(ctx); err != nil {
		return err
	}

	dataRc, err := blob.DataAsync(ctx)
	if err != nil {
		return err
	}
	defer dataRc.Close()

	if lastModified == nil {
		lastModified = new(time.Time)
	}
	cacheIsPublic := !repo.IsPrivate && repo.Owner.Visibility == structs.VisibleTypePublic
	blobSize := blob.Size(ctx)
	span.SetAttributes(
		attribute.String("owner_visibility", repo.Owner.Visibility.String()),
		attribute.Bool("cache_is_public", cacheIsPublic),
		attribute.Int64("blob_size", blobSize),
	)
	httplib.ServeUserContentByReader(ctx.Req, ctx.Resp, blobSize, dataRc, httplib.ServeHeaderOptions{
		Filename:      path.Base(filePath),
		CacheIsPublic: cacheIsPublic,
		CacheDuration: setting.StaticCacheTime,
		LastModified:  *lastModified,
	})
	outcome = "served"
	return nil
}
