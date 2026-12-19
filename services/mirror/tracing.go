// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package mirror

import (
	"context"
	"errors"

	"gitea.dev/models/db"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/services/mirror")

var (
	errSyncFailed       = errors.New("mirror sync failed")
	errRemoteNotAllowed = errors.New("remote address is not allowed")
)

func failCurrent(ctx context.Context, err error) {
	if err == nil {
		err = errSyncFailed
	}
	span := trace.SpanFromContext(ctx)
	span.RecordError(err)
	span.SetStatus(codes.Error, err.Error())
}

func countRows(ctx context.Context, table, cond string, args ...any) int64 {
	n, err := db.GetEngine(ctx).Table(table).Where(cond, args...).Count()
	if err != nil {
		failCurrent(ctx, err)
		return -1
	}
	return n
}
