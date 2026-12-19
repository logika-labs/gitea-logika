// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

// Package parsetrace closes the span of a registry's package metadata parse
package parsetrace

import (
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// End records what the parse made of the upload; a parse error is the uploader's package refused, not a fault of ours
func End(span trace.Span, name, version string, err error) {
	EndAs(span, "parsed", name, version, err)
}

// EndAs is End for a parse whose success is not a package upload (an npm deprecation)
func EndAs(span trace.Span, outcome, name, version string, err error) {
	attrs := []attribute.KeyValue{
		attribute.String("package_name_parsed", name),
		attribute.String("package_version_parsed", version),
	}
	if err != nil {
		outcome = "refused_invalid"
		attrs = append(attrs, attribute.String("package_parse_error", err.Error()))
	}
	span.SetAttributes(append(attrs, attribute.String("outcome", outcome))...)
	span.End()
}
