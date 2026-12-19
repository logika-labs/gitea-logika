// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package session

import (
	"context"
	"crypto/sha256"
	"encoding/hex"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/modules/session")

// recordBackendError makes a failure loud that go-chi's session middleware only prints: the user's session data is lost
func recordBackendError(provider, op string, err error) {
	if err == nil {
		return
	}
	_, span := tracer.Start(context.Background(), "session_backend_error", trace.WithAttributes(
		attribute.String("session_provider", provider),
		attribute.String("session_op", op),
	))
	span.RecordError(err)
	span.SetStatus(codes.Error, err.Error())
	span.End()
}

// observedRawStore saves through a real provider's store and records a failed save
type observedRawStore struct {
	RawStore
	provider string
}

func (s *observedRawStore) Release() error {
	err := s.RawStore.Release()
	recordBackendError(s.provider, "save", err)
	return err
}

// sidDigest tells two session ids apart without logging either
func sidDigest(sid string) string {
	if sid == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(sid))
	return hex.EncodeToString(sum[:4])
}
