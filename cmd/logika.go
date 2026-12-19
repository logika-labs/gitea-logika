// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"context"
	"errors"
	"strings"

	auth_model "gitea.dev/models/auth"
	"gitea.dev/models/db"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/private"
	"gitea.dev/modules/util"

	"github.com/urfave/cli/v3"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/cmd")

// failError is what fail returns: urfave/cli prints nothing for it and exits 1, while the span still gets the reason
type failError struct{ msg string }

func (e failError) Error() string { return "" }
func (e failError) ExitCode() int { return 1 }

// endSpan closes a command's span on every exit: an outcome preset as "refused_*" is the operator's or client's own input, any other error fails the span
func endSpan(span trace.Span, outcome string, err error) {
	switch {
	case err != nil && strings.HasPrefix(outcome, "refused_"):
	case err != nil:
		outcome = "failed"
		msg := err.Error()
		if fe, ok := errors.AsType[failError](err); ok {
			msg = fe.msg
			err = errors.New(fe.msg)
		}
		span.RecordError(err)
		span.SetStatus(codes.Error, msg)
	case outcome == "":
		outcome = "done"
	}
	span.SetAttributes(attribute.String("outcome", outcome))
	span.End()
}

// withCommandSpan gives a command with no event of its own its unit of work
func withCommandSpan(action cli.ActionFunc) cli.ActionFunc {
	return func(ctx context.Context, c *cli.Command) (err error) {
		ctx, span := tracer.Start(ctx, "cli_command", trace.WithAttributes(attribute.String("cli_command", c.FullName())))
		defer func() { endSpan(span, refusalOf(err), err) }()
		return action(ctx, c)
	}
}

// startManagerSpan opens the client side of a gitea manager command, which the running server carries out
func startManagerSpan(ctx context.Context, command string) (context.Context, trace.Span) {
	return tracer.Start(ctx, "manager_request", trace.WithAttributes(attribute.String("manager_command", command)))
}

// endManagerSpan logs the server's answer: an answer the command swallowed still fails the span
func endManagerSpan(span trace.Span, extra private.ResponseExtra, err error) {
	span.SetAttributes(
		attribute.Int64("private_api_status", int64(extra.StatusCode)),
		attribute.Bool("cli_exit_failed", err != nil),
	)
	outcome := ""
	if extra.HasError() {
		if outcome = refusedByServer(span, extra); outcome == "" && err == nil {
			span.RecordError(extra.Error)
			span.SetStatus(codes.Error, extra.Error.Error())
			span.SetAttributes(attribute.String("outcome", "failed"))
			span.End()
			return
		}
		if err == nil {
			err = extra.Error
		}
	}
	endSpan(span, outcome, err)
}

// setRowsListed logs, on a listing command's span, the rows printed beside the rows stored, counted apart
func setRowsListed(ctx context.Context, listed, stored int64) {
	trace.SpanFromContext(ctx).SetAttributes(attribute.Int64("cli_rows_listed", listed), attribute.Int64("cli_rows_stored", stored))
}

// refusedByServer logs the private API's answer to a failed call: a 4xx is the server refusing the client's own request, anything else a failure
func refusedByServer(span trace.Span, extra private.ResponseExtra) string {
	span.SetAttributes(attribute.Int64("private_api_status", int64(extra.StatusCode)))
	if extra.StatusCode >= 400 && extra.StatusCode < 500 {
		return "refused_by_server"
	}
	return ""
}

// setStoredUser logs the user's row as stored after a command wrote it, read apart from the struct the write was given
func setStoredUser(ctx context.Context, span trace.Span, userID int64) {
	u, err := user_model.GetUserByID(ctx, userID)
	if err != nil {
		span.RecordError(err)
		return
	}
	span.SetAttributes(
		attribute.Bool("user_is_admin_after", u.IsAdmin),
		attribute.Bool("user_is_active_after", u.IsActive),
		attribute.Bool("user_is_restricted_after", u.IsRestricted),
		attribute.Bool("must_change_password_after", u.MustChangePassword),
		attribute.String("user_type_after", u.Type.DisplayName()),
	)
}

// setStoredAccessToken logs the token's row as stored, read by its id alone so another user's token would show
func setStoredAccessToken(ctx context.Context, span trace.Span, tokenID int64) {
	t := &auth_model.AccessToken{}
	has, err := db.GetEngine(ctx).ID(tokenID).Get(t)
	if err != nil {
		span.RecordError(err)
		return
	}
	if !has {
		t.UID, t.Scope = 0, ""
	}
	span.SetAttributes(
		attribute.Int64("access_token_id", tokenID),
		attribute.Int64("access_token_owner_id", t.UID),
		attribute.String("access_token_scope_stored", string(t.Scope)),
	)
}

// refusalOf names the refusal an error from the models stands for, "" for one that is ours to fix
func refusalOf(err error) string {
	switch {
	case errors.Is(err, util.ErrNotExist):
		return "refused_not_found"
	case errors.Is(err, util.ErrAlreadyExist):
		return "refused_already_exists"
	case errors.Is(err, util.ErrInvalidArgument):
		return "refused_invalid_input"
	case errors.Is(err, util.ErrPermissionDenied):
		return "refused_permission"
	}
	return ""
}

// authSourceFlagAttrs logs what an auth source command was asked for, flags left out included
func authSourceFlagAttrs(c *cli.Command, authType auth_model.Type) []attribute.KeyValue {
	activeRequested := !c.Bool("not-active")
	if c.IsSet("active") {
		activeRequested = c.Bool("active")
	}
	attrs := []attribute.KeyValue{
		attribute.Int64("auth_source_type", int64(authType)),
		attribute.Bool("skip_local_2fa_set", c.IsSet("skip-local-2fa")),
		attribute.Bool("skip_local_2fa_requested", c.Bool("skip-local-2fa")),
		attribute.Bool("auth_source_active_set", c.IsSet("active") || c.IsSet("not-active")),
		attribute.Bool("auth_source_active_requested", activeRequested),
	}
	if c.IsSet("id") {
		attrs = append(attrs, attribute.Int64("auth_source_id", c.Int64("id")))
	}
	return attrs
}

func setAuthSourceBefore(span trace.Span, source *auth_model.Source) {
	span.SetAttributes(
		attribute.Int64("auth_source_type_found", int64(source.Type)),
		attribute.Bool("auth_source_active_before", source.IsActive),
		attribute.String("auth_source_two_factor_policy_before", source.TwoFactorPolicy),
	)
}

// setAuthSourceAfter logs the source as handed to be stored
func setAuthSourceAfter(span trace.Span, source *auth_model.Source) {
	span.SetAttributes(
		attribute.Bool("auth_source_active_after", source.IsActive),
		attribute.String("auth_source_two_factor_policy_after", source.TwoFactorPolicy),
	)
}
