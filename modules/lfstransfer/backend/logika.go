// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package backend

import (
	"context"
	"errors"

	"github.com/charmbracelet/git-lfs-transfer/transfer"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/modules/lfstransfer/backend")

// lfsCall logs one command of the LFS-over-SSH client as the internal API call it makes
type lfsCall struct {
	span    trace.Span
	status  int
	outcome string
}

func startLFSCall(ctx context.Context, command, op string, attrs ...attribute.KeyValue) *lfsCall {
	_, span := tracer.Start(ctx, "lfs_transfer_call", trace.WithAttributes(append(attrs,
		attribute.String("lfs_transfer_command", command),
		attribute.String("lfs_operation", op),
	)...))
	return &lfsCall{span: span}
}

func (c *lfsCall) end(err error) {
	outcome := c.outcome
	switch {
	case outcome != "":
	case err == nil:
		outcome = "done"
	case c.status >= 400 && c.status < 500:
		outcome = "refused" // the server's answer to the user's request: no permission, no such object or lock
	case errors.Is(err, transfer.ErrMissingData) || errors.Is(err, transfer.ErrCorruptData):
		outcome = "refused_bad_args" // the client sent back an id argument we can't read
	default:
		outcome = "failed"
		c.span.RecordError(err)
		c.span.SetStatus(codes.Error, err.Error())
	}
	if c.status != 0 {
		c.span.SetAttributes(attribute.Int64("private_api_status", int64(c.status)))
	}
	c.span.SetAttributes(attribute.String("outcome", outcome))
	c.span.End()
}
