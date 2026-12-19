// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"gitea.dev/models/db"
	"gitea.dev/models/organization"
	packages_model "gitea.dev/models/packages"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/storage"
	user_service "gitea.dev/services/user"

	"github.com/urfave/cli/v3"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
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
		Action: runDeleteUser,
	}
}

func runDeleteUser(ctx context.Context, c *cli.Command) (err error) {
	ctx, span := tracer.Start(ctx, "admin_user_delete", trace.WithAttributes(
		attribute.Bool("user_selected_by_id", c.IsSet("id")),
		attribute.Bool("user_selected_by_name", c.IsSet("username")),
		attribute.Bool("user_selected_by_email", c.IsSet("email")),
		attribute.Bool("user_delete_purge", c.Bool("purge")),
	))
	var outcome string
	defer func() { endSpan(span, outcome, err) }()
	if c.IsSet("id") {
		span.SetAttributes(attribute.Int64("user_id_requested", c.Int64("id")))
	}

	if !c.IsSet("id") && !c.IsSet("username") && !c.IsSet("email") {
		outcome = "refused_no_selector"
		return errors.New("You must provide the id, username or email of a user to delete")
	}

	if !setting.IsInTesting {
		if err := initDB(ctx); err != nil {
			return err
		}
	}

	if err := storage.Init(); err != nil {
		return err
	}

	var user *user_model.User
	if c.IsSet("email") {
		user, err = user_model.GetUserByEmail(ctx, c.String("email"))
	} else if c.IsSet("username") {
		user, err = user_model.GetUserByName(ctx, c.String("username"))
	} else {
		user, err = user_model.GetUserByID(ctx, c.Int64("id"))
	}
	if err != nil {
		outcome = refusalOf(err)
		return err
	}
	span.SetAttributes(attribute.Int64("user_id", user.ID))
	if c.IsSet("username") && user.LowerName != strings.ToLower(strings.TrimSpace(c.String("username"))) {
		outcome = "refused_selector_mismatch"
		return fmt.Errorf("the user %s who has email %s does not match the provided username %s", user.Name, c.String("email"), c.String("username"))
	}

	if c.IsSet("id") && user.ID != c.Int64("id") {
		outcome = "refused_selector_mismatch"
		return fmt.Errorf("the user %s does not match the provided id %d", user.Name, c.Int64("id"))
	}

	if err = user_service.DeleteUser(ctx, user, c.Bool("purge")); err != nil {
		if user_model.IsErrDeleteLastAdminUser(err) {
			outcome = "refused_last_admin"
		} else if repo_model.IsErrUserOwnRepos(err) || organization.IsErrUserHasOrgs(err) || packages_model.IsErrUserOwnPackages(err) {
			outcome = "refused_owns_content"
		}
		return err
	}
	usersLeft, err := db.GetEngine(ctx).ID(user.ID).Count(&user_model.User{})
	if err != nil {
		return err
	}
	reposLeft, err := db.GetEngine(ctx).Where("owner_id = ?", user.ID).Count(&repo_model.Repository{})
	if err != nil {
		return err
	}
	span.SetAttributes(attribute.Int64("user_rows_left", usersLeft), attribute.Int64("owned_repos_left", reposLeft))
	return nil
}
