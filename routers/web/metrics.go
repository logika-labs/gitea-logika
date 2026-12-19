// Copyright 2018 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package web

import (
	"crypto/subtle"
	"net/http"

	"gitea.dev/modules/setting"

	"github.com/prometheus/client_golang/prometheus/promhttp"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"strings"
)

// Metrics validate auth token and render prometheus metrics
var tracer = otel.Tracer("gitea.dev/routers/web")

func Metrics(resp http.ResponseWriter, req *http.Request) {
	header := req.Header.Get("Authorization")
	_, span := tracer.Start(req.Context(), "web_metrics_access", trace.WithAttributes(
		attribute.Bool("metrics_token_configured", setting.Metrics.Token != ""),
		attribute.Bool("authorization_header_present", header != ""),
		attribute.Bool("authorization_is_bearer", strings.HasPrefix(header, "Bearer ")),
		attribute.Int64("authorization_length", int64(len(header))),
		attribute.Int64("expected_authorization_length", int64(len("Bearer "+setting.Metrics.Token))),
	))
	outcome := "served"
	defer func() {
		span.SetAttributes(attribute.String("outcome", outcome))
		span.End()
	}()
	if setting.Metrics.Token == "" {
		promhttp.Handler().ServeHTTP(resp, req)
		return
	}
	if header == "" {
		outcome = "refused_missing_token"
		http.Error(resp, "", http.StatusUnauthorized)
		return
	}
	got := []byte(header)
	want := []byte("Bearer " + setting.Metrics.Token)
	if subtle.ConstantTimeCompare(got, want) != 1 {
		outcome = "refused_wrong_token"
		http.Error(resp, "", http.StatusUnauthorized)
		return
	}
	promhttp.Handler().ServeHTTP(resp, req)
}
