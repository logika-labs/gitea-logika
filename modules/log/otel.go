// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package log

import (
	"context"
	"strings"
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
	level := event.Level
	// an operator's deprecated config option is not a code fault: config_load reports it in deprecated_options
	if level == ERROR && strings.HasPrefix(event.MsgSimpleText, "Deprecation: ") && strings.HasPrefix(event.Filename, "modules/setting/") {
		level = WARN
	}
	var record otellog.Record
	record.SetTimestamp(event.Time)
	record.SetSeverityText(level.String())
	record.SetBody(attribute.StringValue(event.MsgSimpleText))
	switch {
	case level >= FATAL:
		record.SetSeverity(otellog.SeverityFatal)
	case level >= ERROR:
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
