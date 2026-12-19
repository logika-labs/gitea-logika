// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package packages

import (
	"context"

	packages_model "gitea.dev/models/packages"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/services/packages")

// finishSpan closes a unit of work with its outcome, failing it when err is set
func finishSpan(span trace.Span, err error, outcome string) {
	span.SetAttributes(attribute.String("outcome", outcome))
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.End()
}

// StartIndexBuild opens the span of a registry index (re)build, closed by FinishIndexBuild
func StartIndexBuild(ctx context.Context, packageType packages_model.Type, ownerID int64, scope string) (context.Context, trace.Span) {
	return tracer.Start(ctx, "package_index_build", trace.WithAttributes(
		attribute.String("package_type", string(packageType)),
		attribute.Int64("owner_id", ownerID),
		attribute.String("package_index_scope", scope),
	))
}

func FinishIndexBuild(span trace.Span, err error) {
	finishSpan(span, err, util.Iif(err == nil, "done", "failed"))
}
