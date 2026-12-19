// Copyright 2020 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package password

import (
	"context"
	"errors"
	"fmt"
	"unicode/utf8"

	"gitea.dev/modules/auth/password/pwn"
	"gitea.dev/modules/setting"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/modules/auth/password")

var ErrIsPwned = errors.New("password has been pwned")

type ErrIsPwnedRequest struct {
	err error
}

func IsErrIsPwnedRequest(err error) bool {
	_, ok := err.(ErrIsPwnedRequest)
	return ok
}

func (err ErrIsPwnedRequest) Error() string {
	return fmt.Sprintf("using Have-I-Been-Pwned service failed: %v", err.err)
}

func (err ErrIsPwnedRequest) Unwrap() error {
	return err.err
}

// IsPwned checks whether a password has been pwned
// If a password has not been pwned, no error is returned.
func IsPwned(ctx context.Context, password string) (err error) {
	if !setting.PasswordCheckPwn {
		return nil
	}

	var count int64
	outcome := "clean"
	ctx, span := tracer.Start(ctx, "password_pwned_check", trace.WithAttributes(attribute.Int64("password_length", int64(utf8.RuneCountInString(password)))))
	defer func() {
		span.SetAttributes(attribute.Int64("pwned_count", count), attribute.String("outcome", outcome))
		if outcome == "failed" {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()

	count, err = pwn.New().CheckPassword(ctx, password, true)
	if err != nil {
		outcome = "failed"
		return ErrIsPwnedRequest{err}
	}

	if count > 0 {
		outcome = "pwned"
		return ErrIsPwned
	}

	return nil
}
