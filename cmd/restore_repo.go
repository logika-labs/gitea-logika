// Copyright 2020 The Gitea Authors. All rights reserved.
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

func newRestoreRepositoryCommand() *cli.Command {
	return &cli.Command{
		Name:        "restore-repo",
		Usage:       "Restore the repository from disk",
		Description: "This is a command for restoring the repository data.",
		Action:      runRestoreRepository,
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:    "repo_dir",
				Aliases: []string{"r"},
				Value:   "./data",
				Usage:   "Repository dir path to restore from",
			},
			&cli.StringFlag{
				Name:  "owner_name",
				Value: "",
				Usage: "Restore destination owner name",
			},
			&cli.StringFlag{
				Name:  "repo_name",
				Value: "",
				Usage: "Restore destination repository name",
			},
			&cli.StringFlag{
				Name:  "units",
				Value: "",
				Usage: `Which items will be restored, one or more units should be separated as comma.
wiki, issues, labels, releases, release_assets, milestones, pull_requests, comments are allowed. Empty means all units.`,
			},
			&cli.BoolFlag{
				Name:  "validation",
				Usage: "Sanity check the content of the files before trying to load them",
			},
		},
	}
}

func runRestoreRepository(ctx context.Context, c *cli.Command) (err error) {
	setting.MustInstalled()
	var units []string
	if s := c.String("units"); s != "" {
		units = strings.Split(s, ",")
	}
	ctx, span := tracer.Start(ctx, "restore_repo", trace.WithAttributes(
		attribute.StringSlice("restore_units", units),
		attribute.Bool("restore_validation", c.Bool("validation")),
	))
	var outcome string
	defer func() { endSpan(span, outcome, err) }()
	extra := private.RestoreRepo(
		ctx,
		c.String("repo_dir"),
		c.String("owner_name"),
		c.String("repo_name"),
		units,
		c.Bool("validation"),
	)
	if extra.HasError() {
		outcome = refusedByServer(span, extra)
	}
	return handleCliResponseExtra(extra)
}
