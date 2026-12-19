// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package gitcmd

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
)

var tracer = otel.Tracer("gitea.dev/modules/git/gitcmd")

// subcommand is git's verb: the first argument that is no option, skipping "-c key=value"
func (c *Command) subcommand() string {
	for i := 0; i < len(c.args); i++ {
		switch arg := c.args[i]; {
		case arg == "-c" || arg == "-C":
			i++
		case strings.HasPrefix(arg, "-"):
		default:
			return arg[:min(len(arg), 32)]
		}
	}
	return ""
}

// waitOutcome classifies how a started command ended. A non-zero exit is the caller's to judge:
// many git commands answer "no" by their exit code.
func (c *Command) waitOutcome(err error) string {
	if unwrapped, ok := UnwrapPipelineError(context.Cause(c.cmdCtx)); ok && unwrapped == nil {
		return "stopped_early" // the pipeline read what it needed and killed the process on purpose
	}
	switch {
	case err == nil:
		return "ok"
	case c.pipelineErr != nil:
		return "pipeline_error"
	case errors.Is(context.Cause(c.cmdCtx), context.DeadlineExceeded):
		return "failed_timeout"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	}
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok && exitErr.ExitCode() > 0 {
		return "exited_nonzero"
	}
	if c.cmdCtx != nil && c.cmdCtx.Err() != nil {
		return "cancelled"
	}
	return "failed"
}

func startOutcome(brokenArgs bool, err error) string {
	switch {
	case brokenArgs:
		return "failed_broken_args"
	case errors.Is(err, context.Canceled):
		return "cancelled" // the caller gave up before the process started
	}
	return "failed_start"
}

func (c *Command) endOtelSpan(outcome string, err error) {
	span := c.otelSpan
	if span == nil {
		return
	}
	c.otelSpan = nil
	if c.cmd != nil && c.cmd.ProcessState != nil {
		span.SetAttributes(attribute.Int64("git_exit_code", int64(c.cmd.ProcessState.ExitCode())))
	}
	if !c.cmdStartTime.IsZero() {
		span.SetAttributes(attribute.Int64("git_elapsed_ms", time.Since(c.cmdStartTime).Milliseconds()))
	}
	if strings.HasPrefix(outcome, "failed") && err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.SetAttributes(attribute.String("outcome", outcome))
	span.End()
}
