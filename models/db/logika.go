// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package db

import (
	"context"

	"gitea.dev/modules/log"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/models/db")

// failTxSpan makes a failed commit or rollback loud: the work the caller believes done or undone is neither.
func failTxSpan(ctx context.Context, step string, err error) {
	if err == nil {
		return
	}
	if span := trace.SpanFromContext(ctx); span.IsRecording() {
		span.RecordError(err, trace.WithAttributes(attribute.String("db_tx_step", step)))
		span.SetStatus(codes.Error, "database transaction "+step+" failed: "+err.Error())
		return
	}
	log.Error("database transaction %s failed: %v", step, err)
}
