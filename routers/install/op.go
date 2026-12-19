// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package install

import (
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/routers/install")

type installOpKey struct{}

type installOp struct {
	span    trace.Span
	outcome string
}

func startInstallOp(ctx *context.Context) *installOp {
	_, span := tracer.Start(ctx, "install_submit")
	op := &installOp{span: span}
	ctx.SetContextValue(installOpKey{}, op)
	return op
}

func (op *installOp) end() {
	if op.outcome == "" {
		op.outcome = "unlabelled"
	}
	op.span.SetAttributes(attribute.String("outcome", op.outcome))
	op.span.End()
}

func setInstallAttrs(ctx *context.Context, attrs ...attribute.KeyValue) {
	if op, ok := ctx.Value(installOpKey{}).(*installOp); ok {
		op.span.SetAttributes(attrs...)
	}
}

func installOutcome(ctx *context.Context, outcome string) {
	if op, ok := ctx.Value(installOpKey{}).(*installOp); ok && op.outcome == "" {
		op.outcome = outcome
	}
}

func installFailed(ctx *context.Context, err error) {
	if op, ok := ctx.Value(installOpKey{}).(*installOp); ok {
		op.span.RecordError(err)
		op.span.SetStatus(codes.Error, err.Error())
		op.outcome = "failed"
	}
}
