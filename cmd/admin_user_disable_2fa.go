// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"context"
	"errors"
	"fmt"
	"strings"

	auth_model "gitea.dev/models/auth"
	"gitea.dev/models/db"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/setting"

	"github.com/urfave/cli/v3"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

func microcmdUserDisableTwoFactor() *cli.Command {
	return &cli.Command{
		Name:  "disable-2fa",
		Usage: "Disable two-factor authentication for a user",
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:    "username",
				Aliases: []string{"u"},
				Usage:   "Username of the user to disable 2FA for",
			},
			&cli.Int64Flag{
				Name:  "id",
				Usage: "ID of the user to disable 2FA for",
			},
		},
		Action: runDisableTwoFactor,
	}
}

func runDisableTwoFactor(ctx context.Context, c *cli.Command) (err error) {
	ctx, span := tracer.Start(ctx, "admin_user_disable_2fa", trace.WithAttributes(
		attribute.Bool("user_selected_by_id", c.IsSet("id")),
		attribute.Bool("user_selected_by_name", c.IsSet("username")),
	))
	var outcome string
	defer func() { endSpan(span, outcome, err) }()
	if c.IsSet("id") {
		span.SetAttributes(attribute.Int64("user_id_requested", c.Int64("id")))
	}
	if !c.IsSet("id") && !c.IsSet("username") {
		outcome = "refused_no_selector"
		return errors.New("either --id or --username must be provided")
	}

	if !setting.IsInTesting {
		if err := initDB(ctx); err != nil {
			return err
		}
	}

	var user *user_model.User
	if c.IsSet("id") {
		user, err = user_model.GetUserByID(ctx, c.Int64("id"))
	} else {
		user, err = user_model.GetUserByName(ctx, c.String("username"))
	}
	if err != nil {
		outcome = refusalOf(err)
		return err
	}
	span.SetAttributes(attribute.Int64("user_id", user.ID))

	// When both selectors are given, make sure they refer to the same user.
	if c.IsSet("id") && c.IsSet("username") && user.LowerName != strings.ToLower(strings.TrimSpace(c.String("username"))) {
		outcome = "refused_selector_mismatch"
		return fmt.Errorf("the user with id %d is %q, which does not match the provided username %q", user.ID, user.Name, c.String("username"))
	}

	totpBefore, err := db.GetEngine(ctx).Where("uid = ?", user.ID).Count(&auth_model.TwoFactor{})
	if err != nil {
		return err
	}
	webAuthnBefore, err := db.GetEngine(ctx).Where("user_id = ?", user.ID).Count(&auth_model.WebAuthnCredential{})
	if err != nil {
		return err
	}
	span.SetAttributes(attribute.Int64("two_factor_before", totpBefore+webAuthnBefore))

	totp, webAuthn, err := auth_model.DisableTwoFactor(ctx, user.ID)
	if err != nil {
		return err
	}
	totpLeft, err := db.GetEngine(ctx).Where("uid = ?", user.ID).Count(&auth_model.TwoFactor{})
	if err != nil {
		return err
	}
	webAuthnLeft, err := db.GetEngine(ctx).Where("user_id = ?", user.ID).Count(&auth_model.WebAuthnCredential{})
	if err != nil {
		return err
	}
	span.SetAttributes(
		attribute.Int64("totp_removed", totp),
		attribute.Int64("webauthn_removed", webAuthn),
		attribute.Int64("two_factor_left", totpLeft+webAuthnLeft),
	)

	cprintf(c, "Disabled 2FA for user %q (removed %d TOTP and %d WebAuthn credential(s))\n", user.Name, totp, webAuthn)
	return nil
}
