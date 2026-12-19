// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"context"
	"strings"

	"gitea.dev/modules/private"
	"gitea.dev/modules/setting"

	"github.com/urfave/cli/v3"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

func newActionsCommand() *cli.Command {
	return &cli.Command{
		Name:  "actions",
		Usage: "Manage Gitea Actions",
		Commands: []*cli.Command{
			newActionsGenerateRunnerTokenCommand(),
		},
	}
}

func newActionsGenerateRunnerTokenCommand() *cli.Command {
	return &cli.Command{
		Name:    "generate-runner-token",
		Usage:   "Generate a new token for a runner to use to register with the server",
		Action:  runGenerateActionsRunnerToken,
		Aliases: []string{"grt"},
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:    "scope",
				Aliases: []string{"s"},
				Value:   "",
				Usage:   "{owner}[/{repo}] - leave empty for a global runner",
			},
		},
	}
}

func runGenerateActionsRunnerToken(ctx context.Context, c *cli.Command) (err error) {
	setting.MustInstalled()

	scope := c.String("scope")
	ctx, span := tracer.Start(ctx, "actions_runner_token_generate", trace.WithAttributes(
		attribute.String("runner_scope_kind", runnerScopeKind(scope)),
	))
	var outcome string
	defer func() { endSpan(span, outcome, err) }()

	respText, extra := private.GenerateActionsRunnerToken(ctx, scope)
	if extra.HasError() {
		outcome = refusedByServer(span, extra)
		return handleCliResponseExtra(extra)
	}
	span.SetAttributes(attribute.Int64("token_length", int64(len(strings.TrimSpace(respText.Text)))))
	cprintln(c, respText.Text)
	return nil
}

// runnerScopeKind tells which level a runner registers at without naming the owner or repository
func runnerScopeKind(scope string) string {
	switch {
	case scope == "":
		return "global"
	case strings.Contains(scope, "/"):
		return "repo"
	default:
		return "owner"
	}
}
