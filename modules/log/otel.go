// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package log

import (
	"context"
	"sync/atomic"

	"go.opentelemetry.io/otel/attribute"
	otellog "go.opentelemetry.io/otel/log"
)

var otelLogger atomic.Pointer[otellog.Logger]

// ExportToOpenTelemetry also sends every logger's warnings and errors to the provider, so they reach Logika
func ExportToOpenTelemetry(provider otellog.LoggerProvider) {
	logger := provider.Logger("gitea.dev/modules/log")
	otelLogger.Store(&logger)
}

func exportEvent(event *Event) {
	logger := otelLogger.Load()
	if logger == nil || event.Level < WARN {
		return
	}
	var record otellog.Record
	record.SetTimestamp(event.Time)
	record.SetSeverityText(event.Level.String())
	record.SetBody(attribute.StringValue(event.MsgSimpleText))
	switch {
	case event.Level >= FATAL:
		record.SetSeverity(otellog.SeverityFatal)
	case event.Level >= ERROR:
		record.SetSeverity(otellog.SeverityError)
	default:
		record.SetSeverity(otellog.SeverityWarn)
	}
	record.AddAttributes(
		attribute.String("code.function", event.Caller),
		attribute.String("code.filepath", event.Filename),
		attribute.Int("code.lineno", event.Line),
	)
	if event.Stacktrace != "" {
		record.AddAttributes(attribute.String("exception.stacktrace", event.Stacktrace))
	}
	(*logger).Emit(context.Background(), record)
}
