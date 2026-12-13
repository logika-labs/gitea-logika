// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"context"
	"errors"
	"fmt"
	"gitea.dev/modules/util"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"strings"

	user_model "gitea.dev/models/user"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/storage"
	user_service "gitea.dev/services/user"

	"github.com/urfave/cli/v3"
)

func microcmdUserDelete() *cli.Command {
	return &cli.Command{
		Name:  "delete",
		Usage: "Delete specific user by id, name or email",
		Flags: []cli.Flag{
			&cli.Int64Flag{
				Name:  "id",
				Usage: "ID of user of the user to delete",
			},
			&cli.StringFlag{
				Name:    "username",
				Aliases: []string{"u"},
				Usage:   "Username of the user to delete",
			},
			&cli.StringFlag{
				Name:    "email",
				Aliases: []string{"e"},
				Usage:   "Email of the user to delete",
			},
			&cli.BoolFlag{
				Name:  "purge",
				Usage: "Purge user, all their repositories, organizations and comments",
			},
		},
		Action: tracedCommand("user_delete", runDeleteUser),
	}
}

func runDeleteUser(ctx context.Context, c *cli.Command) error {
	if !c.IsSet("id") && !c.IsSet("username") && !c.IsSet("email") {
		return refuseCommand(ctx, "no_selector", errors.New("You must provide the id, username or email of a user to delete"))
	}

	if !setting.IsInTesting {
		if err := initDB(ctx); err != nil {
			return err
		}
	}

	if err := storage.Init(); err != nil {
		return err
	}

	var err error
	var user *user_model.User
	if c.IsSet("email") {
		user, err = user_model.GetUserByEmail(ctx, c.String("email"))
	} else if c.IsSet("username") {
		user, err = user_model.GetUserByName(ctx, c.String("username"))
	} else {
		user, err = user_model.GetUserByID(ctx, c.Int64("id"))
	}
	if err != nil {
		return err
	}
	trace.SpanFromContext(ctx).SetAttributes(attribute.Int64("user_id", user.ID), attribute.Bool("admin_purge", c.Bool("purge")))
	if c.IsSet("username") && user.LowerName != strings.ToLower(strings.TrimSpace(c.String("username"))) {
		return refuseCommand(ctx, "selector_mismatch", fmt.Errorf("the user %s who has email %s does not match the provided username %s", user.Name, c.String("email"), c.String("username")))
	}

	if c.IsSet("id") && user.ID != c.Int64("id") {
		return refuseCommand(ctx, "selector_mismatch", fmt.Errorf("the user %s does not match the provided id %d", user.Name, c.Int64("id")))
	}

	err = user_service.DeleteUser(ctx, user, c.Bool("purge"))
	_, errAfter := user_model.GetUserByID(ctx, user.ID)
	trace.SpanFromContext(ctx).SetAttributes(attribute.Int64("admin_user_remaining", util.Iif[int64](errAfter == nil, 1, 0)))
	return err
}
