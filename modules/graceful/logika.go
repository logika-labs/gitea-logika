// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package graceful

import (
	"context"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/modules/graceful")

func hammerMillis(d time.Duration) int64 {
	if d < 0 {
		return -1
	}
	return d.Milliseconds()
}

// shutdownTraceCtx is the server_shutdown span's context, nil while no shutdown has begun
func (g *Manager) shutdownTraceCtx() context.Context {
	g.lock.RLock()
	defer g.lock.RUnlock()
	return g.shutdownSpanCtx
}

func (srv *Server) logForceClosed(connections int64) {
	ctx := GetManager().shutdownTraceCtx()
	if ctx == nil {
		ctx = context.Background()
	}
	_, span := tracer.Start(ctx, "server_shutdown.connections_closed", trace.WithAttributes(
		attribute.String("server_address", srv.address),
		attribute.Int64("connections_force_closed", connections),
	))
	span.End()
}
