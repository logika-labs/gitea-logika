// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package common

import (
	"net/http"
	"net/url"

	"gitea.dev/modules/httplib"
	"gitea.dev/modules/setting"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// FetchRedirectDelegate helps the "fetch" requests to redirect to the correct location
func FetchRedirectDelegate(resp http.ResponseWriter, req *http.Request) {
	// When use "fetch" to post requests and the response is a redirect, browser's "location.href = uri" has limitations.
	// 1. change "location" from old "/foo" to new "/foo#hash", the browser will not reload the page.
	// 2. when use "window.reload()", the hash is not respected, the newly loaded page won't scroll to the hash target.
	// The typical page is "issue comment" page. The backend responds "/owner/repo/issues/1#comment-2",
	// then frontend needs this delegate to redirect to the new location with hash correctly.
	redirect := req.FormValue("redirect")
	redirectHost, appHost := "", ""
	if u, err := url.Parse(redirect); err == nil {
		redirectHost = u.Host
	}
	if u, err := url.Parse(setting.AppURL); err == nil {
		appHost = u.Host
	}
	_, span := tracer.Start(req.Context(), "fetch_redirect", trace.WithAttributes(
		attribute.String("http_method", req.Method),
		attribute.String("redirect_host", redirectHost),
		attribute.String("app_url_host", appHost),
		attribute.String("request_host", req.Host),
	))
	defer span.End()
	if req.Method != http.MethodPost || !httplib.IsCurrentGiteaSiteURL(req.Context(), redirect) {
		span.SetAttributes(attribute.String("outcome", "refused_invalid"))
		http.Error(resp, "Bad Request", http.StatusBadRequest)
		return
	}
	span.SetAttributes(attribute.String("outcome", "redirected"))
	// no OpenRedirect, the "redirect" is validated by "IsCurrentGiteaSiteURL" above
	resp.Header().Set("Location", redirect)
	resp.WriteHeader(http.StatusSeeOther)
}
