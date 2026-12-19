// Copyright 2021 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package oauth2

import (
	"net/http"
	"net/url"
	"strings"

	"gitea.dev/modules/setting"
	"gitea.dev/modules/util"

	"github.com/markbates/goth"
	"github.com/markbates/goth/gothic"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// Callout redirects request/response pair to authenticate against the provider
func (source *Source) Callout(request *http.Request, response http.ResponseWriter) (err error) {
	_, span := tracer.Start(request.Context(), "oauth2_source_callout", trace.WithAttributes(
		attribute.Int64("auth_source_id", source.AuthSource.ID),
		attribute.String("oauth2_provider", source.Provider),
		attribute.String("oauth2_callback_url", setting.AppURL+"user/oauth2/"+url.PathEscape(source.AuthSource.Name)+"/callback"),
	))
	outcome := "failed"
	defer func() {
		span.SetAttributes(attribute.String("outcome", outcome))
		endSpan(span, err)
	}()

	// not sure if goth is thread safe (?) when using multiple providers
	request.Header.Set(ProviderHeaderKey, source.AuthSource.Name)

	// don't use the default gothic begin handler to prevent issues when some error occurs
	// normally the gothic library will write some custom stuff to the response instead of our own nice error page
	// gothic.BeginAuthHandler(response, request)

	gothRWMutex.RLock()
	defer gothRWMutex.RUnlock()

	authURL, err := gothic.GetAuthURL(response, request)
	if err == nil {
		if parsed, parseErr := url.Parse(authURL); parseErr == nil {
			query := parsed.Query()
			span.SetAttributes(
				attribute.String("oauth2_auth_url_host", parsed.Host),
				attribute.Int64("oauth2_auth_url_state_length", int64(len(query.Get("state")))),
			)
			if query.Has("redirect_uri") {
				span.SetAttributes(attribute.String("oauth2_auth_url_redirect_uri", query.Get("redirect_uri")))
			}
		}
		outcome = "redirected"
		http.Redirect(response, request, authURL, http.StatusTemporaryRedirect)
	} else if strings.Contains(err.Error(), "no provider for ") {
		outcome = "failed_no_provider"
	}
	return err
}

// Callback handles OAuth callback, resolve to a goth user and send back to original url
// this will trigger a new authentication request, but because we save it in the session we can use that
func (source *Source) Callback(request *http.Request, response http.ResponseWriter) (_ goth.User, err error) {
	_, span := tracer.Start(request.Context(), "oauth2_source_callback", trace.WithAttributes(
		attribute.Int64("auth_source_id", source.AuthSource.ID),
		attribute.String("oauth2_provider", source.Provider),
		attribute.String("auth_source_name", source.AuthSource.Name),
		attribute.Int64("oauth2_state_given_length", int64(len(request.FormValue("state")))),
	))
	outcome := "failed"
	defer func() {
		if err != nil {
			if refusal := callbackRefusal(err); refusal != "" {
				outcome = refusal
			} else if strings.Contains(err.Error(), "Data too long") || err.Error() == "securecookie: the value is too long" {
				outcome = "failed_token_too_long"
			}
		}
		span.SetAttributes(attribute.String("outcome", outcome))
		endSpan(span, util.Iif(strings.HasPrefix(outcome, "refused_"), nil, err))
	}()

	// not sure if goth is thread safe (?) when using multiple providers
	request.Header.Set(ProviderHeaderKey, source.AuthSource.Name)

	gothRWMutex.RLock()
	defer gothRWMutex.RUnlock()

	user, err := gothic.CompleteUserAuth(response, request)
	if err != nil {
		return user, err
	}
	span.SetAttributes(
		attribute.String("oauth2_user_provider", user.Provider),
		attribute.Int64("external_id_length", int64(len(user.UserID))),
		attribute.Int64("oauth2_access_token_length", int64(len(user.AccessToken))),
	)
	outcome = "completed"
	return user, nil
}
