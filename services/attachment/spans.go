// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package attachment

import (
	"context"
	"errors"

	repo_model "gitea.dev/models/repo"
	"gitea.dev/modules/logika"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// uploadAttachment stores an uploaded file as an attachment, refusing a type or size the settings do not allow.
func uploadAttachment(ctx context.Context, file *UploaderFile, allowedTypes string, maxFileSize int64, attach *repo_model.Attachment) (stored *repo_model.Attachment, err error) {
	ctx, span := logika.Tracer.Start(ctx, "attachment_upload", trace.WithAttributes(
		attribute.Int64("repo_id", attach.RepoID),
		attribute.Int64("actor_user_id", attach.UploaderID),
		attribute.Int64("attachment_size_declared", file.size),
		attribute.Int64("attachment_size_limit", maxFileSize),
		attribute.Bool("attachment_has_allowed_types", allowedTypes != ""),
	))
	defer func() {
		outcome := "stored"
		switch {
		case err == nil:
			span.SetAttributes(attribute.Int64("attachment_size_stored", stored.Size))
		case errors.Is(err, util.ErrContentTooLarge):
			outcome = "refused_too_large"
		case errors.Is(err, util.ErrInvalidArgument), errors.Is(err, util.ErrUnprocessableContent):
			outcome = "refused_type"
		default:
			outcome = "error"
			logika.Fail(span, err)
		}
		span.SetAttributes(attribute.String("outcome", outcome))
		span.End()
	}()
	return storeAttachment(ctx, file, allowedTypes, maxFileSize, attach)
}
