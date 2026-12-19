// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"context"
	"errors"
	"fmt"

	auth_model "gitea.dev/models/auth"
	user_model "gitea.dev/models/user"

	"github.com/urfave/cli/v3"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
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
		Action: runGenerateAccessToken,
	}
}

func runGenerateAccessToken(ctx context.Context, c *cli.Command) (err error) {
	ctx, span := tracer.Start(ctx, "admin_user_generate_access_token", trace.WithAttributes(
		attribute.String("access_token_scope_requested", c.String("scopes")),
	))
	var outcome string
	defer func() { endSpan(span, outcome, err) }()
	if !c.IsSet("username") {
		outcome = "refused_no_selector"
		return errors.New("you must provide a username to generate a token for")
	}

	if err := initDB(ctx); err != nil {
		return err
	}

	user, err := user_model.GetUserByName(ctx, c.String("username"))
	if err != nil {
		outcome = refusalOf(err)
		return err
	}
	span.SetAttributes(attribute.Int64("user_id", user.ID))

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
		outcome = "refused_name_taken"
		return errors.New("access token name has been used already")
	}

	// make sure the scopes are valid
	accessTokenScope, err := auth_model.AccessTokenScope(c.String("scopes")).Normalize()
	if err != nil {
		outcome = "refused_invalid_token_scope"
		return fmt.Errorf("invalid access token scope provided: %w", err)
	}
	span.SetAttributes(attribute.String("access_token_scope", string(accessTokenScope)))
	if !accessTokenScope.HasPermissionScope() {
		outcome = "refused_invalid_token_scope"
		return errors.New("access token does not have any permission")
	}
	t.Scope = accessTokenScope

	// create the token
	if err := auth_model.NewAccessToken(ctx, t); err != nil {
		return err
	}
	setStoredAccessToken(ctx, span, t.ID)

	if c.Bool("raw") {
		cprintln(c, t.Token)
	} else {
		cprintf(c, "Access token was successfully created: %s\n", t.Token)
	}

	return nil
}
