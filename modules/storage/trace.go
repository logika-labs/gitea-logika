// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package storage

import (
	"context"

	"gitea.dev/modules/logika"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// tracedSave runs one object save as a storage_save event: what was asked (size is -1 when unknown) beside what was written.
func tracedSave(backend, path string, size int64, save func() (int64, error)) (written int64, err error) {
	_, span := logika.Tracer.Start(context.Background(), "storage_save", trace.WithAttributes(
		attribute.String("storage_backend", backend), attribute.String("storage_object_path", path),
		attribute.Int64("storage_bytes_requested", size)))
	defer span.End()
	written, err = save()
	outcome := "saved"
	if err != nil {
		outcome = "failed"
		logika.Fail(span, err)
	}
	span.SetAttributes(attribute.String("storage_save_outcome", outcome), attribute.Int64("storage_bytes_written", written))
	return written, err
}
