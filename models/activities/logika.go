// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package activities

import (
	"gitea.dev/modules/logika"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// endSpan closes a span of a unit of work: outcome "error" marks the span failed with err, any other outcome is an
// answer the code gave on purpose.
func endSpan(span trace.Span, outcome string, err error) {
	span.SetAttributes(attribute.String("outcome", outcome))
	if outcome == "error" {
		logika.Fail(span, err)
	}
	span.End()
}
