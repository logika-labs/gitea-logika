// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"context"

	user_model "gitea.dev/models/user"
	"gitea.dev/modules/optional"
	"gitea.dev/modules/setting"
	user_service "gitea.dev/services/user"

	"github.com/urfave/cli/v3"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

func microcmdUserChangeType() *cli.Command {
	return &cli.Command{
		Name:   "change-type",
		Usage:  "Convert an account between the user and bot types",
		Action: runChangeUserType,
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:     "username",
				Aliases:  []string{"u"},
				Usage:    "The user to convert",
				Required: true,
			},
			&cli.StringFlag{
				Name:     "user-type",
				Usage:    "New user type: User or Bot",
				Required: true,
			},
		},
	}
}

func runChangeUserType(ctx context.Context, c *cli.Command) (err error) {
	ctx, span := tracer.Start(ctx, "admin_user_change_type", trace.WithAttributes(
		attribute.String("user_type_requested", c.String("user-type")),
	))
	var outcome string
	defer func() { endSpan(span, outcome, err) }()
	targetType, err := parseUserTypeFlag(c.String("user-type"))
	if err != nil {
		outcome = "refused_invalid_flags"
		return err
	}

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
	span.SetAttributes(attribute.Int64("user_id", user.ID), attribute.String("user_type_before", user.Type.DisplayName()))

	if err := user_service.UpdateUser(ctx, user, &user_service.UpdateOptions{UserType: optional.Some(targetType)}); err != nil {
		outcome = refusalOf(err)
		return err
	}
	setStoredUser(ctx, span, user.ID)

	cprintf(c, "%s's type has been successfully changed to %s!\n", user.Name, targetType.DisplayName())
	return nil
}
