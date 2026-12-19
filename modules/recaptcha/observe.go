// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package recaptcha

import (
	"errors"
	"net/http"
	"slices"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// captchaAnswer is what the provider answered: a sign-up is refused as the user's fault only when it judged the token
type captchaAnswer struct {
	httpStatus      int
	parsed, success bool
	codes           []string
	emptyToken      bool // refused before asking the provider
}

var tokenFaultCodes = []string{"missing-input-response", "invalid-input-response", "timeout-or-duplicate", "invalid-or-already-seen-response"}

func (a *captchaAnswer) end(span trace.Span, err error) {
	outcome := "failed"
	switch {
	case a.parsed && a.success:
		outcome = "passed"
	case a.parsed && a.httpStatus == http.StatusOK && !slices.ContainsFunc(a.codes, func(c string) bool { return !slices.Contains(tokenFaultCodes, c) }):
		outcome = "rejected"
	case a.emptyToken:
		outcome = "rejected_empty_token"
	}
	attrs := []attribute.KeyValue{attribute.Int64("captcha_http_status", int64(a.httpStatus)), attribute.String("outcome", outcome)}
	if a.parsed {
		attrs = append(attrs, attribute.Bool("captcha_provider_success", a.success), attribute.StringSlice("captcha_error_codes", a.codes))
	}
	span.SetAttributes(attrs...)
	if outcome == "failed" {
		if err == nil {
			err = errors.New("captcha provider gave no usable answer")
		}
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.End()
}
