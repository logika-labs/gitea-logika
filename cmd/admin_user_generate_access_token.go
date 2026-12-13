// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"context"
	"errors"
	"fmt"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	auth_model "gitea.dev/models/auth"
	user_model "gitea.dev/models/user"

	"github.com/urfave/cli/v3"
)

func newUserGenerateAccessTokenCommand() *cli.Command {
	return &cli.Command{
		Name:  "generate-access-token",
		Usage: "Generate an access token for a specific user",
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:    "username",
				Aliases: []string{"u"},
				Usage:   "Username",
			},
			&cli.StringFlag{
				Name:    "token-name",
				Aliases: []string{"t"},
				Usage:   "Token name",
				Value:   "gitea-admin",
			},
			&cli.BoolFlag{
				Name:  "raw",
				Usage: "Display only the token value",
			},
			&cli.StringFlag{
				Name:  "scopes",
				Value: "all",
				Usage: `Comma separated list of scopes to apply to access token, examples: "all", "public-only,read:issue", "write:repository,write:user"`,
			},
		},
		Action: tracedCommand("user_generate_access_token", runGenerateAccessToken),
	}
}

func runGenerateAccessToken(ctx context.Context, c *cli.Command) error {
	if !c.IsSet("username") {
		return errors.New("you must provide a username to generate a token for")
	}

	if err := initDB(ctx); err != nil {
		return err
	}

	user, err := user_model.GetUserByName(ctx, c.String("username"))
	if err != nil {
		return err
	}

	trace.SpanFromContext(ctx).SetAttributes(attribute.Int64("user_id", user.ID))
	// construct token with name and user so we can make sure it is unique
	t := &auth_model.AccessToken{
		Name: c.String("token-name"),
		UID:  user.ID,
	}

	exist, err := auth_model.AccessTokenByNameExists(ctx, t)
	if err != nil {
		return err
	}
	if exist {
		return refuseCommand(ctx, "token_name_used", errors.New("access token name has been used already"))
	}

	// make sure the scopes are valid
	accessTokenScope, err := auth_model.AccessTokenScope(c.String("scopes")).Normalize()
	if err != nil {
		return refuseCommand(ctx, "token_scope", fmt.Errorf("invalid access token scope provided: %w", err))
	}
	if !accessTokenScope.HasPermissionScope() {
		return refuseCommand(ctx, "token_scope", errors.New("access token does not have any permission"))
	}
	t.Scope = accessTokenScope

	// create the token
	if err := auth_model.NewAccessToken(ctx, t); err != nil {
		return err
	}

	trace.SpanFromContext(ctx).SetAttributes(attribute.Bool("admin_access_token_created", true), attribute.String("admin_access_token_scope", string(accessTokenScope)))
	if c.Bool("raw") {
		cprintln(c, t.Token)
	} else {
		cprintf(c, "Access token was successfully created: %s\n", t.Token)
	}

	return nil
}
