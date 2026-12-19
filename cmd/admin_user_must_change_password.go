// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"context"
	"errors"
	"strings"

	"gitea.dev/models/db"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/setting"

	"github.com/urfave/cli/v3"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"xorm.io/builder"
)

func microcmdUserMustChangePassword() *cli.Command {
	return &cli.Command{
		Name:   "must-change-password",
		Usage:  "Set the must change password flag for the provided users or all users",
		Action: runMustChangePassword,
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

func runMustChangePassword(ctx context.Context, c *cli.Command) (err error) {
	mustChangePassword := !c.Bool("unset")
	all := c.Bool("all")
	exclude := c.StringSlice("exclude")
	ctx, span := tracer.Start(ctx, "admin_user_must_change_password", trace.WithAttributes(
		attribute.Bool("must_change_password_requested", mustChangePassword),
		attribute.Bool("users_all_requested", all),
		attribute.Int64("users_named", int64(c.NArg())),
		attribute.Int64("users_excluded", int64(len(exclude))),
	))
	var outcome string
	defer func() { endSpan(span, outcome, err) }()

	if c.NArg() == 0 && !c.IsSet("all") {
		outcome = "refused_no_selector"
		return errors.New("either usernames or --all must be provided")
	}

	if !setting.IsInTesting {
		if err := initDB(ctx); err != nil {
			return err
		}
	}

	inScope, alreadySet, err := countMustChangePasswordScope(ctx, all, mustChangePassword, c.Args().Slice(), exclude)
	if err != nil {
		return err
	}
	span.SetAttributes(attribute.Int64("users_in_scope", inScope), attribute.Int64("users_already_set", alreadySet))

	n, err := user_model.SetMustChangePassword(ctx, all, mustChangePassword, c.Args().Slice(), exclude)
	if err != nil {
		outcome = refusalOf(err)
		return err
	}
	span.SetAttributes(attribute.Int64("users_updated", n))

	// codeql[disable-next-line=go/clear-text-logging]
	cprintf(c, "Updated %d users setting MustChangePassword to %t\n", n, mustChangePassword)
	return nil
}

// countMustChangePasswordScope counts the accounts the command promises to cover, and those of them already holding the requested flag
func countMustChangePasswordScope(ctx context.Context, all, mustChangePassword bool, include, exclude []string) (inScope, alreadySet int64, err error) {
	lower := func(names []string) []string {
		out := make([]string, 0, len(names))
		for _, n := range names {
			if n = strings.ToLower(strings.TrimSpace(n)); n != "" {
				out = append(out, n)
			}
		}
		return out
	}
	scope := builder.NewCond()
	if !all {
		scope = scope.And(builder.In("lower_name", lower(include)))
	}
	if ex := lower(exclude); len(ex) > 0 {
		scope = scope.And(builder.NotIn("lower_name", ex))
	}
	if inScope, err = db.GetEngine(ctx).Where(scope).Count(&user_model.User{}); err != nil {
		return 0, 0, err
	}
	alreadySet, err = db.GetEngine(ctx).Where(scope.And(builder.Eq{"must_change_password": mustChangePassword})).Count(&user_model.User{})
	return inScope, alreadySet, err
}
