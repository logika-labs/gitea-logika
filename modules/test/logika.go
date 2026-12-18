// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"gitea.dev/modules/log"

	"logika.host/logikaotel"
)

// StartLogika exports the test's spans only under `logika test`, which sets the key, so plain `go test` runs without it
func StartLogika() (shutdown func(), err error) {
	if os.Getenv("OTEL_EXPORTER_OTLP_HEADERS") == "" {
		return func() {}, nil
	}
	dir, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	for !fileExists(filepath.Join(dir, "logika.json")) {
		parent := filepath.Dir(dir)
		if parent == dir {
			return nil, fmt.Errorf("no logika.json above the test's directory")
		}
		dir = parent
	}
	inst, err := logikaotel.Start(context.Background(),
		logikaotel.WithServiceVersion("test"),
		logikaotel.WithLedger(filepath.Join(dir, "logika.json")),
	)
	if err != nil {
		return nil, err
	}
	log.ExportToOpenTelemetry(inst.LoggerProvider())
	return func() { _ = inst.Shutdown(context.Background()) }, nil
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
