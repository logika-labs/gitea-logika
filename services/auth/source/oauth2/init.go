// Copyright 2021 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package oauth2

import (
	"context"
	"encoding/gob"
	"fmt"
	"net/http"
	"sync"
	"uuid"

	"gitea.dev/models/auth"
	"gitea.dev/models/db"
	"gitea.dev/modules/log"
	"gitea.dev/modules/optional"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/util"

	"github.com/gorilla/sessions"
	"github.com/markbates/goth/gothic"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

var gothRWMutex = sync.RWMutex{}

// ProviderHeaderKey is the HTTP header key
const ProviderHeaderKey = "gitea-oauth2-provider"

// Init initializes the oauth source
func Init(ctx context.Context) error {
	// Lock our mutex
	gothRWMutex.Lock()

	gob.Register(&sessions.Session{}) // TODO: CHI-SESSION-GOB-REGISTER. FIXME: it seems to be an abuse, why the Session struct itself is stored in session store again?

	gothic.Store = &SessionsStore{
		maxLength: int64(setting.OAuth2.MaxTokenLength),
	}

	gothic.SetState = func(req *http.Request) string {
		return uuid.New().String()
	}

	gothic.GetProviderName = func(req *http.Request) (string, error) {
		return req.Header.Get(ProviderHeaderKey), nil
	}

	// Unlock our mutex
	gothRWMutex.Unlock()

	return initOAuth2Sources(ctx, "start")
}

// ResetOAuth2 clears existing OAuth2 providers and loads them from DB
func ResetOAuth2(ctx context.Context) error {
	ClearProviders()
	return initOAuth2Sources(ctx, "reset")
}

// initOAuth2Sources is used to load and register all active OAuth2 providers
func initOAuth2Sources(ctx context.Context, kind string) (err error) {
	ctx, span := tracer.Start(ctx, "oauth2_sources_init", trace.WithAttributes(
		attribute.String("oauth2_init_kind", kind),
		attribute.Int64("oauth2_goth_providers_before", int64(gothProviderCount())),
	))
	outcome := "failed"
	var registered, registerFailed, wrongConfig int
	defer func() {
		span.SetAttributes(
			attribute.String("outcome", outcome),
			attribute.Int64("oauth2_sources_registered", int64(registered)),
			attribute.Int64("oauth2_sources_register_failed", int64(registerFailed)),
			attribute.Int64("oauth2_sources_wrong_config", int64(wrongConfig)),
			attribute.Int64("oauth2_goth_providers_after", int64(gothProviderCount())),
		)
		spanErr := err
		if spanErr == nil && registerFailed+wrongConfig > 0 {
			spanErr = fmt.Errorf("%d of the active OAuth2 sources could not be registered", registerFailed+wrongConfig)
		}
		endSpan(span, spanErr)
	}()
	authSources, err := db.Find[auth.Source](ctx, auth.FindSourcesOptions{
		IsActive:  optional.Some(true),
		LoginType: auth.OAuth2,
	})
	if err != nil {
		return err
	}
	span.SetAttributes(attribute.Int64("oauth2_sources_active", int64(len(authSources))))
	for _, source := range authSources {
		oauth2Source, ok := source.Cfg.(*Source)
		if !ok {
			wrongConfig++
			continue
		}
		err := oauth2Source.RegisterSource()
		if err != nil {
			registerFailed++
			log.Error("Unable to register source: %s due to Error: %v.", source.Name, err)
			continue
		}
		registered++
	}
	outcome = util.Iif(registerFailed+wrongConfig > 0, "done_with_failures", "done")
	return nil
}
