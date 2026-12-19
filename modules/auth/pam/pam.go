// Copyright 2014 The Gogs Authors. All rights reserved.
// SPDX-License-Identifier: MIT

//go:build pam

package pam

import (
	"context"
	"errors"

	"github.com/msteinert/pam/v2"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/modules/auth/pam")

// Supported is true when built with PAM
var Supported = true

// Auth pam auth service
func Auth(serviceName, userName, passwd string) (login string, err error) {
	stage, outcome := "start", "failed"
	_, span := tracer.Start(context.Background(), "pam_authenticate", trace.WithAttributes(attribute.String("pam_service", serviceName)))
	defer func() {
		span.SetAttributes(attribute.String("pam_stage", stage), attribute.Int64("pam_login_length", int64(len(login))), attribute.String("outcome", outcome))
		if outcome == "failed" {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()

	t, err := pam.StartFunc(serviceName, userName, func(s pam.Style, msg string) (string, error) {
		switch s {
		case pam.PromptEchoOff:
			return passwd, nil
		case pam.PromptEchoOn, pam.ErrorMsg, pam.TextInfo:
			return "", nil
		}
		return "", errors.New("Unrecognized PAM message style")
	})
	if err != nil {
		return "", err
	}
	defer t.End()

	stage = "authenticate"
	if err = t.Authenticate(0); err != nil {
		// the PAM stack judged the credentials; anything else (unreachable service, bad config) is ours
		if errors.Is(err, pam.ErrAuth) || errors.Is(err, pam.ErrUserUnknown) || errors.Is(err, pam.ErrMaxtries) || errors.Is(err, pam.ErrPermDenied) {
			outcome = "refused"
		}
		return "", err
	}

	stage = "account"
	if err = t.AcctMgmt(0); err != nil {
		if errors.Is(err, pam.ErrAcctExpired) || errors.Is(err, pam.ErrNewAuthtokReqd) || errors.Is(err, pam.ErrPermDenied) {
			outcome = "refused_account"
		}
		return "", err
	}

	// PAM login names might suffer transformations in the PAM stack.
	// We should take whatever the PAM stack returns for it.
	stage = "get_user"
	if login, err = t.GetItem(pam.User); err != nil {
		return login, err
	}
	stage, outcome = "done", "authenticated"
	return login, nil
}
