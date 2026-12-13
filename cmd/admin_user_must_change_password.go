// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"context"
	"errors"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	user_model "gitea.dev/models/user"
	"gitea.dev/modules/setting"

	"github.com/urfave/cli/v3"
)

func microcmdUserMustChangePassword() *cli.Command {
	return &cli.Command{
		Name:   "must-change-password",
		Usage:  "Set the must change password flag for the provided users or all users",
		Action: tracedCommand("user_must_change_password", runMustChangePassword),
		Flags: []cli.Flag{
			&cli.BoolFlag{
				Name:    "all",
				Aliases: []string{"A"},
				Usage:   "All users must change password, except those explicitly excluded with --exclude",
			},
			&cli.StringSliceFlag{
				Name:    "exclude",
				Aliases: []string{"e"},
				Usage:   "Do not change the must-change-password flag for these users",
			},
			&cli.BoolFlag{
				Name:  "unset",
				Usage: "Instead of setting the must-change-password flag, unset it",
			},
		},
	}
}

func runMustChangePassword(ctx context.Context, c *cli.Command) error {
	if c.NArg() == 0 && !c.IsSet("all") {
		return refuseCommand(ctx, "no_selector", errors.New("either usernames or --all must be provided"))
	}

	mustChangePassword := !c.Bool("unset")
	all := c.Bool("all")
	exclude := c.StringSlice("exclude")

	if !setting.IsInTesting {
		if err := initDB(ctx); err != nil {
			return err
		}
	}

	n, err := user_model.SetMustChangePassword(ctx, all, mustChangePassword, c.Args().Slice(), exclude)
	if err != nil {
		return err
	}

	trace.SpanFromContext(ctx).SetAttributes(attribute.Int64("admin_users_updated", n), attribute.Bool("admin_all_users", all),
		attribute.Int64("admin_users_named", int64(c.NArg())), attribute.Int64("admin_users_excluded", int64(len(exclude))))
	// codeql[disable-next-line=go/clear-text-logging]
	cprintf(c, "Updated %d users setting MustChangePassword to %t\n", n, mustChangePassword)
	return nil
}
