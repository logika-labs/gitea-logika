// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package websocket

import (
	gocontext "context"
	"net/http"
	"time"

	"gitea.dev/modules/graceful"
	"gitea.dev/modules/log"
	"gitea.dev/services/context"
	"gitea.dev/services/pubsub"
	websocket_service "gitea.dev/services/websocket"

	gitea_ws "github.com/coder/websocket"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/routers/web/websocket")

const (
	pingInterval = 30 * time.Second
	pingTimeout  = 10 * time.Second
	writeTimeout = 10 * time.Second

	// First code in the IANA library/framework reserved range (3000–3999).
	// Sentinel for an unauthenticated session so the SharedWorker can tell
	// "your cookie is gone" apart from a transient network failure and stop
	// reconnecting in a tight loop.
	closeCodeUnauthenticated gitea_ws.StatusCode = 3000
)

func Serve(ctx *context.Context) {
	attrs := []attribute.KeyValue{
		attribute.Bool("websocket_upgrade_requested", ctx.Req.Header.Get("Upgrade") != ""),
		attribute.Bool("is_signed_in", ctx.IsSigned),
	}
	if ctx.Doer != nil {
		attrs = append(attrs, attribute.Int64("actor_id", ctx.Doer.ID))
	}
	_, span := tracer.Start(ctx, "web_websocket_session", trace.WithAttributes(attrs...))
	outcome, sent, backlogged, snapshot := "", 0, 0, 0
	defer func() {
		span.SetAttributes(attribute.String("outcome", outcome), attribute.Int64("websocket_messages_sent", int64(sent)),
			attribute.Int64("websocket_backlog_messages", int64(backlogged)), attribute.Int64("websocket_snapshot_messages", int64(snapshot)))
		span.End()
	}()

	// Answer plain GETs (health checks, crawlers) here; letting Accept reject them
	// would log an error per request. Same reply it would have sent.
	if ctx.Req.Header.Get("Upgrade") == "" {
		outcome = "refused_no_upgrade"
		ctx.Resp.Header().Set("Connection", "Upgrade")
		ctx.Resp.Header().Set("Upgrade", "websocket")
		ctx.Resp.WriteHeader(http.StatusUpgradeRequired)
		return
	}

	if !ctx.IsSigned {
		outcome = "refused_unauthenticated"
		rejectUnauthenticated(ctx, span)
		return
	}

	ch, cancel := pubsub.DefaultBroker.Subscribe(pubsub.UserTopic(ctx.Doer.ID)) // before the snapshot, so no change falls between them
	defer cancel()

	conn, err := gitea_ws.Accept(ctx.Resp, ctx.Req, nil)
	if err != nil {
		outcome = "failed_accept"
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		log.Error("websocket: accept failed: %v", err)
		return
	}
	defer conn.CloseNow() //nolint:errcheck // best-effort close

	sessionID := ctx.Session.ID()

	// Ping requires a concurrent reader to observe the pong frame; CloseRead
	// spawns one and cancels its context when the peer goes away.
	wsCtx := conn.CloseRead(ctx.Req.Context())
	shutdownCtx := graceful.GetManager().ShutdownContext()
	pingTicker := time.NewTicker(pingInterval)
	defer pingTicker.Stop()

	send := func(brokerPayload []byte) error {
		eventDataBytes := websocket_service.EventForSession(brokerPayload, sessionID)
		if eventDataBytes == nil {
			return nil
		}
		writeCtx, cancelWrite := gocontext.WithTimeout(wsCtx, writeTimeout) // a stalled peer must not starve the ping ticker
		defer cancelWrite()
		err := conn.Write(writeCtx, gitea_ws.MessageText, eventDataBytes)
		if err != nil {
			log.Trace("websocket: write failed: %v", err)
		} else {
			sent++
		}
		return err
	}

	var backlog [][]byte // published before the snapshot read, so it must not follow the snapshot
	for len(ch) > 0 {
		backlog = append(backlog, <-ch)
	}
	userData := websocket_service.UserData(wsCtx, ctx.Doer)
	backlogged, snapshot = len(backlog), len(userData)
	for _, brokerPayload := range append(backlog, userData...) {
		if err := send(brokerPayload); err != nil {
			outcome = "closed_write_failed" // the peer went away or stalled; not ours to fix
			return
		}
	}

	for {
		select {
		case <-wsCtx.Done():
			outcome = "closed_by_peer"
			return
		case <-shutdownCtx.Done():
			outcome = "closed_shutdown"
			return
		case <-pingTicker.C:
			pingCtx, cancelPing := gocontext.WithTimeout(wsCtx, pingTimeout)
			err := conn.Ping(pingCtx)
			cancelPing()
			if err != nil {
				outcome = "closed_ping_failed"
				log.Trace("websocket: ping failed: %v", err)
				return
			}
		case brokerPayload, ok := <-ch:
			if !ok {
				outcome = "closed_broker"
				return
			}
			if err := send(brokerPayload); err != nil {
				outcome = "closed_write_failed"
				return
			}
		}
	}
}

// rejectUnauthenticated upgrades only to close, so clients stop reconnecting.
func rejectUnauthenticated(ctx *context.Context, span trace.Span) {
	conn, err := gitea_ws.Accept(ctx.Resp, ctx.Req, nil)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		log.Error("websocket: accept failed: %v", err)
		return
	}
	_ = conn.Close(closeCodeUnauthenticated, "unauthenticated")
}
