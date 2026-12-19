// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package lfs

import (
	"context"
	"errors"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// clientOperation logs one batch of objects a mirror or migration downloads from or uploads to another LFS server
type clientOperation struct {
	span     trace.Span
	returned int64
}

func startClientOperation(ctx context.Context, kind, operation string, requested int) (context.Context, *clientOperation) {
	ctx, span := tracer.Start(ctx, "lfs_client_operation", trace.WithAttributes(
		attribute.String("lfs_client_kind", kind),
		attribute.String("lfs_operation", operation),
		attribute.Int64("lfs_objects_requested", int64(requested)),
	))
	return ctx, &clientOperation{span: span}
}

func (op *clientOperation) end(err error) {
	outcome := "done"
	if err != nil {
		outcome = "failed"
		if errors.Is(err, context.Canceled) {
			outcome = "cancelled"
		} else {
			op.span.RecordError(err)
			op.span.SetStatus(codes.Error, err.Error())
		}
	}
	op.span.SetAttributes(
		attribute.String("outcome", outcome),
		attribute.Int64("lfs_objects_returned", op.returned),
	)
	op.span.End()
}
