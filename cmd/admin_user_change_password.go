// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"context"
	"errors"
	"fmt"

	user_model "gitea.dev/models/user"
	"gitea.dev/modules/auth/password"
	"gitea.dev/modules/optional"
	"gitea.dev/modules/setting"
	user_service "gitea.dev/services/user"

	"github.com/urfave/cli/v3"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

func microcmdUserChangePassword() *cli.Command {
	return &cli.Command{
		Name:   "change-password",
		Usage:  "Change a user's password",
		Action: runChangePassword,
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:     "username",
				Aliases:  []string{"u"},
				Usage:    "The user to change password for",
				Required: true,
			},
			&cli.StringFlag{
				Name:     "password",
				Aliases:  []string{"p"},
				Usage:    "New password to set for user",
				Required: true,
			},
			&cli.BoolFlag{
				Name:  "must-change-password",
				Usage: "User must change password (can be disabled by --must-change-password=false)",
				Value: true,
			},
		},
	}
}

func runChangePassword(ctx context.Context, c *cli.Command) (err error) {
	ctx, span := tracer.Start(ctx, "admin_user_change_password", trace.WithAttributes(
		attribute.Int64("password_length", int64(len(c.String("password")))),
		attribute.Int64("min_password_length", int64(setting.MinPasswordLength)),
		attribute.Bool("must_change_password_requested", c.Bool("must-change-password")),
	))
	var outcome string
	defer func() { endSpan(span, outcome, err) }()
	if !setting.IsInTesting {
		if err := initDB(ctx); err != nil {
			return err
		}
	}

	user, err := user_model.GetUserByName(ctx, c.String("username"))
	if err != nil {
		outcome = refusalOf(err)
		return err
	}
	span.SetAttributes(attribute.Int64("user_id", user.ID))
	hashBefore := user.Passwd

	opts := &user_service.UpdateAuthOptions{
		Password:           optional.Some(c.String("password")),
		MustChangePassword: optional.Some(c.Bool("must-change-password")),
	}
	if err := user_service.UpdateAuth(ctx, user, opts); err != nil {
		switch {
		case errors.Is(err, password.ErrMinLength):
			outcome = "refused_password_too_short"
			return fmt.Errorf("password is not long enough, needs to be at least %d characters", setting.MinPasswordLength)
		case errors.Is(err, password.ErrComplexity):
			outcome = "refused_password_complexity"
			return errors.New("password does not meet complexity requirements")
		case errors.Is(err, password.ErrIsPwned):
			outcome = "refused_password_pwned"
			return errors.New("the password is in a list of stolen passwords previously exposed in public data breaches, please try again with a different password, to see more details: https://haveibeenpwned.com/Passwords")
		default:
			return err
		}
	}

	stored, err := user_model.GetUserByID(ctx, user.ID)
	if err != nil {
		return err
	}
	span.SetAttributes(
		attribute.Bool("password_hash_changed", stored.Passwd != hashBefore),
		attribute.Bool("must_change_password_after", stored.MustChangePassword),
	)

	cprintf(c, "%s's password has been successfully updated!\n", user.Name)
	return nil
}
