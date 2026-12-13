// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package generic

import (
	"gitea.dev/modules/logika"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// uploadRecord is one package_generic_upload event: the name, file name and version as they arrived, and how the request ended.
type uploadRecord struct {
	span trace.Span
}

func startUpload(ctx *context.Context, name, filename, version string) uploadRecord {
	var doerID int64
	if ctx.Doer != nil {
		doerID = ctx.Doer.ID
	}
	_, span := logika.Tracer.Start(ctx, "package_generic_upload", trace.WithAttributes(
		attribute.Int64("package_owner_id", ctx.Package.Owner.ID),
		attribute.Int64("package_doer_id", doerID),
		attribute.String("package_name", name),
		attribute.String("package_file_name", filename),
		attribute.String("package_version", version),
	))
	return uploadRecord{span: span}
}

func (r uploadRecord) end(outcome string, status int, uploadBytes int64, err error) {
	if outcome == "failed" {
		logika.Fail(r.span, err)
	}
	r.span.SetAttributes(
		attribute.String("outcome", outcome),
		attribute.Int("package_http_status", status),
		attribute.Int64("package_upload_bytes", uploadBytes),
	)
	r.span.End()
}
