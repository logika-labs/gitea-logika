// Copyright 2021 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package auth

import (
	"net/http"
	"strings"

	auth_model "gitea.dev/models/auth"
	user_model "gitea.dev/models/user"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// Ensure the struct implements the interface.
var (
	_ Method = &Group{}
)

// Group implements the Auth interface with serval Auth.
type Group struct {
	methods []Method
}

// NewGroup creates a new auth group
func NewGroup(methods ...Method) *Group {
	return &Group{
		methods: methods,
	}
}

// Add adds a new method to group
func (b *Group) Add(method Method) {
	b.methods = append(b.methods, method)
}

// Name returns group's methods name
func (b *Group) Name() string {
	names := make([]string, 0, len(b.methods))
	for _, m := range b.methods {
		names = append(names, m.Name())
	}
	return strings.Join(names, ",")
}

func (b *Group) Verify(req *http.Request, w http.ResponseWriter, store DataStore, sess SessionStore) (_ *user_model.User, err error) {
	_, span := tracer.Start(req.Context(), "auth_verify", trace.WithAttributes(
		attribute.String("auth_methods", b.Name()),
		attribute.Int64("request_unix", unixNow()),
	))
	outcome := "anonymous"
	prevSpan, hadPrev := store.GetData()[authVerifySpanKey]
	store.GetData()[authVerifySpanKey] = span
	defer func() {
		if hadPrev {
			store.GetData()[authVerifySpanKey] = prevSpan
		} else {
			delete(store.GetData(), authVerifySpanKey)
		}
		var spanErr error
		if err != nil {
			if kind := clientAuthErrorKind(err); kind != "" {
				outcome = "refused"
				span.SetAttributes(attribute.String("auth_error_kind", kind))
			} else {
				outcome, spanErr = "failed", err
			}
		}
		span.SetAttributes(attribute.String("outcome", outcome))
		endSpan(span, spanErr)
	}()

	// Try to sign in with each of the enabled plugins
	var retErr error
	for _, m := range b.methods {
		user, err := m.Verify(req, w, store, sess)
		if err != nil {
			if retErr == nil {
				retErr = err
			}
			// Try other methods if this one failed.
			// Some methods may share the same protocol to detect if they are matched.
			// For example, OAuth2 and conan.Auth both read token from "Authorization: Bearer <token>" header,
			// If OAuth2 returns error, we should give conan.Auth a chance to try.
			continue
		}

		// If any method returns a user, we can stop trying.
		// Return the user and ignore any error returned by previous methods.
		if user != nil {
			if store.GetData()["AuthedMethod"] == nil {
				store.GetData()["AuthedMethod"] = m.Name()
			}
			outcome = "signed_in"
			attrs := []attribute.KeyValue{
				attribute.String("auth_method", m.Name()),
				attribute.Int64("actor_id", user.ID),
				attribute.Bool("actor_is_admin", user.IsAdmin),
				attribute.Bool("actor_is_active", user.IsActive),
				attribute.Bool("actor_prohibit_login", user.ProhibitLogin),
				attribute.String("actor_user_type", userTypeName(user)),
			}
			if lm, ok := store.GetData()["LoginMethod"].(string); ok {
				attrs = append(attrs, attribute.String("login_method", lm))
			}
			if scope, ok := store.GetData()["ApiTokenScope"].(auth_model.AccessTokenScope); ok {
				attrs = append(attrs, attribute.String("token_scope", string(scope)))
			}
			span.SetAttributes(attrs...)
			return user, nil
		}
	}

	// If no method returns a user, return the error returned by the first method.
	return nil, retErr
}
