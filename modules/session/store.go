// Copyright 2020 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package session

import (
	"net/http"
	"reflect"

	"gitea.dev/modules/setting"

	"gitea.com/go-chi/session"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

type RawStore = session.RawStore

type Store interface {
	RawStore
	Destroy(http.ResponseWriter, *http.Request) error
}

type mockStoreContextKeyStruct struct{}

var MockStoreContextKey = mockStoreContextKeyStruct{}

// RegenerateSession regenerates the underlying session and returns the new store
func RegenerateSession(resp http.ResponseWriter, req *http.Request) (store Store, err error) {
	var sidBefore string
	// go-chi hands back a typed nil when the request has no session
	if old := GetContextSession(req); old != nil && !(reflect.ValueOf(old).Kind() == reflect.Pointer && reflect.ValueOf(old).IsNil()) {
		sidBefore = old.ID()
	}
	outcome := "regenerated"
	_, span := tracer.Start(req.Context(), "web_session_regenerate", trace.WithAttributes(
		attribute.String("session_id_digest_before", sidDigest(sidBefore)),
	))
	defer func() {
		attrs := []attribute.KeyValue{attribute.String("outcome", outcome)}
		if store != nil {
			attrs = append(attrs, attribute.String("session_id_digest_after", sidDigest(store.ID())))
		}
		span.SetAttributes(attrs...)
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()

	for _, f := range BeforeRegenerateSession {
		f(resp, req)
	}
	if setting.IsInTesting {
		if store, ok := req.Context().Value(MockStoreContextKey).(Store); ok {
			outcome = "mocked"
			return store, nil
		}
	}
	store, err = session.RegenerateSession(resp, req)
	if err != nil {
		outcome = "failed"
	}
	return store, err
}

func GetContextSession(req *http.Request) Store {
	if setting.IsInTesting {
		if store, ok := req.Context().Value(MockStoreContextKey).(Store); ok {
			return store
		}
	}
	return session.GetSession(req)
}

// BeforeRegenerateSession is a list of functions that are called before a session is regenerated.
var BeforeRegenerateSession []func(http.ResponseWriter, *http.Request)
