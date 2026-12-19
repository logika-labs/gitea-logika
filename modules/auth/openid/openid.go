// Copyright 2017 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package openid

import (
	"context"
	"net/http"
	"net/url"
	"sync"
	"time"

	"gitea.dev/modules/egress"
	"gitea.dev/modules/util"

	"github.com/yohcop/openid-go"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/modules/auth/openid")

// For the demo, we use in-memory infinite storage nonce and discovery
// cache. In your app, do not use this as it will eat up memory and
// never
// free it. Use your own implementation, on a better database system.
// If you have multiple servers for example, you may need to share at
// least
// the nonceStore between them.
var (
	nonceStore     = openid.NewSimpleNonceStore()
	discoveryCache = newTimedDiscoveryCache(24 * time.Hour)

	// openIDInstance keeps user-supplied OpenID identifiers within [security] ALLOWED_HOST_LIST
	openIDInstance = sync.OnceValue(func() *openid.OpenID {
		return openid.NewOpenID(&http.Client{
			Timeout:   30 * time.Second,
			Transport: egress.NewSecurityPolicy("openid").NewHTTPTransport(),
		})
	})
)

// Verify handles response from OpenID provider
func Verify(fullURL string) (id string, err error) {
	var mode string
	if u, parseErr := url.Parse(fullURL); parseErr == nil {
		mode = u.Query().Get("openid.mode")
	}
	outcome := "verified"
	_, span := tracer.Start(context.Background(), "openid_verify", trace.WithAttributes(attribute.String("openid_mode", mode)))
	defer func() {
		span.SetAttributes(attribute.Int64("openid_id_length", int64(len(id))), attribute.String("outcome", outcome))
		if outcome == "failed" {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()
	id, err = openIDInstance().Verify(fullURL, discoveryCache, nonceStore)
	if err != nil {
		// the user turned the provider's prompt down: their choice, not a fault
		outcome = util.Iif(mode == "cancel", "refused_cancelled", "failed")
	}
	return id, err
}

// Normalize normalizes an OpenID URI
func Normalize(url string) (id string, err error) {
	return openid.Normalize(url)
}

// RedirectURL redirects browser
func RedirectURL(id, callbackURL, realm string) (string, error) {
	return openIDInstance().RedirectURL(id, callbackURL, realm)
}
