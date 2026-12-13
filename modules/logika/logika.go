// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

// Package logika starts Logika's Go enhancer in a Gitea process and holds what Gitea's spans share: the tracer and
// how a failure is recorded on a span.
package logika

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"logika.host/logikaotel"
)

// Tracer is Gitea's tracer: the global provider's, which is Logika's once Start ran and a no-op otherwise.
var Tracer = otel.Tracer("gitea")

// Start starts the enhancer when an SDK key is configured (OTEL_EXPORTER_OTLP_HEADERS) and returns its shutdown;
// without a key nothing is started and the shutdown does nothing, so Gitea runs as upstream's.
func Start(ctx context.Context, version string) func() {
	if os.Getenv("OTEL_EXPORTER_OTLP_HEADERS") == "" {
		return func() {}
	}
	inst, err := logikaotel.Start(ctx, logikaotel.WithServiceVersion(version), logikaotel.WithLedger(ledgerPath()))
	if err != nil {
		slog.Error("logika: enhancer not started", "error", err)
		return func() {}
	}
	return func() {
		if err := inst.Shutdown(context.Background()); err != nil {
			slog.Error("logika: shutdown", "error", err)
		}
	}
}

// ledgerPath is LOGIKA_LEDGER, else logika.json in the working directory, else the one beside the executable.
func ledgerPath() string {
	if path := os.Getenv("LOGIKA_LEDGER"); path != "" {
		return path
	}
	candidates := []string{"logika.json"}
	if exe, err := os.Executable(); err == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(exe), "logika.json"))
	}
	for _, path := range candidates {
		if abs, err := filepath.Abs(path); err == nil {
			if _, err := os.Stat(abs); err == nil {
				return abs
			}
		}
	}
	return "logika.json"
}

// Fail records err on span and marks it failed; nothing when err is nil.
func Fail(span trace.Span, err error) {
	if err == nil {
		return
	}
	span.RecordError(err)
	span.SetStatus(codes.Error, err.Error())
}

// Planted reports whether LOGIKA_PLANT names this past upstream bug, reinstated for Logika's demo
// (logika-demo/run.sh); it is never set in production.
func Planted(bug string) bool {
	return os.Getenv("LOGIKA_PLANT") == bug
}
