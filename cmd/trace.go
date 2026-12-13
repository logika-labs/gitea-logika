// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"context"
	"errors"

	user_model "gitea.dev/models/user"
	"gitea.dev/modules/util"

	"gitea.dev/modules/logika"

	"github.com/urfave/cli/v3"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

type commandRun struct {
	outcome string
}

type commandRunKey struct{}

// tracedCommand runs an admin or maintenance command as one admin_command event: its name, what it did and how it ended.
// A command that returns an error ends it failed, unless it named the refusal with refuseCommand.
func tracedCommand(name string, run func(ctx context.Context, c *cli.Command) error) func(ctx context.Context, c *cli.Command) error {
	return func(ctx context.Context, c *cli.Command) (err error) {
		ctx, span := logika.Tracer.Start(ctx, "admin_command", trace.WithAttributes(attribute.String("admin_command_name", name)))
		defer span.End()
		cr := &commandRun{outcome: "completed"}
		defer func() {
			if err != nil && cr.outcome == "completed" {
				cr.outcome = "failed"
				if errors.Is(err, util.ErrInvalidArgument) || errors.Is(err, util.ErrNotExist) || errors.Is(err, util.ErrAlreadyExist) ||
					user_model.IsErrUserNotExist(err) || user_model.IsErrUserAlreadyExist(err) {
					cr.outcome = "refused_input"
				}
			}
			span.SetAttributes(attribute.String("admin_outcome", cr.outcome))
			if cr.outcome == "failed" {
				logika.Fail(span, err)
			}
		}()
		return run(context.WithValue(ctx, commandRunKey{}, cr), c)
	}
}

// refuseCommand ends the command as refused for a reason of the operator's own input, and returns err.
func refuseCommand(ctx context.Context, reason string, err error) error {
	if cr, ok := ctx.Value(commandRunKey{}).(*commandRun); ok {
		cr.outcome = "refused_" + reason
	}
	return err
}

// partialCommand ends the command as partly done: some of its items failed and the rest went on.
func partialCommand(ctx context.Context) {
	if cr, ok := ctx.Value(commandRunKey{}).(*commandRun); ok {
		cr.outcome = "partial"
	}
}
