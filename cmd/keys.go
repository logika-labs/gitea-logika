// Copyright 2018 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"gitea.dev/modules/log"
	"gitea.dev/modules/private"

	"github.com/urfave/cli/v3"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// NewKeysCommand returns the internal SSH key lookup sub-command.
func NewKeysCommand() *cli.Command {
	return &cli.Command{
		Name:        "keys",
		Usage:       "(internal) Should only be called by SSH server",
		Hidden:      true, // internal commands shouldn't be visible
		Description: "Queries the Gitea database to get the authorized command for a given ssh key fingerprint",
		Before:      PrepareConsoleLoggerLevel(log.FATAL),
		Action:      runKeys,
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:    "expected",
				Aliases: []string{"e"},
				Value:   "git",
				Usage:   "Expected user for whom provide key commands",
			},
			&cli.StringFlag{
				Name:    "username",
				Aliases: []string{"u"},
				Value:   "",
				Usage:   "Username trying to log in by SSH",
			},
			&cli.StringFlag{
				Name:    "type",
				Aliases: []string{"t"},
				Value:   "",
				Usage:   "Type of the SSH key provided to the SSH Server (requires content to be provided too)",
			},
			&cli.StringFlag{
				Name:    "content",
				Aliases: []string{"k"},
				Value:   "",
				Usage:   "Base64 encoded content of the SSH key provided to the SSH Server (requires type to be provided too)",
			},
		},
	}
}

func runKeys(ctx context.Context, c *cli.Command) (err error) {
	loginUser, expectedUser := strings.TrimSpace(c.String("username")), strings.TrimSpace(c.String("expected"))
	keyType := strings.TrimSpace(c.String("type"))
	ctx, span := tracer.Start(ctx, "ssh_keys_lookup", trace.WithAttributes(
		attribute.Bool("ssh_login_user_set", c.IsSet("username")),
		attribute.String("ssh_login_user", loginUser),
		attribute.String("ssh_expected_user", expectedUser),
		attribute.String("ssh_key_algorithm", keyType),
		attribute.Int64("ssh_key_content_length", int64(len(strings.TrimSpace(c.String("content"))))),
	))
	var outcome string
	defer func() { endSpan(span, outcome, err) }()

	if !c.IsSet("username") {
		outcome = "refused_no_username"
		return errors.New("No username provided")
	}
	// Check username matches the expected username
	if loginUser != expectedUser {
		outcome = "skipped_other_user"
		return nil
	}

	content := ""

	if c.IsSet("type") && c.IsSet("content") {
		content = fmt.Sprintf("%s %s", keyType, strings.TrimSpace(c.String("content")))
	}

	if content == "" {
		outcome = "refused_no_key"
		return errors.New("No key type and content provided")
	}

	setup(ctx, c.Bool("debug"))

	authorizedString, extra := private.AuthorizedPublicKeyForSSH(ctx, content)
	// do not use handleCliResponseExtra or cli.NewExitError, if it exists immediately, it breaks some tests like Test_CmdKeys
	if extra.Error != nil {
		outcome = refusedByServer(span, extra)
		// the server answers an unknown key, which sshd asks about for every key a client offers, as an internal error
		switch msg := extra.Error.Error(); {
		case strings.Contains(msg, "public key does not exist"):
			outcome = "refused_unknown_key"
		case strings.Contains(msg, "CalcFingerprint"):
			outcome = "refused_key_format"
		}
		return extra.Error
	}
	line := strings.TrimSpace(authorizedString.Text)
	span.SetAttributes(
		attribute.Int64("authorized_key_id", authorizedKeyID(line)),
		attribute.Bool("authorized_line_has_offered_key", strings.Contains(line, " "+content+" ")),
	)
	_, _ = fmt.Fprintln(c.Root().Writer, line)
	return nil
}

// authorizedKeyID reads the key id back from the "serv key-<id>" command of an authorized_keys line, 0 when it has none
func authorizedKeyID(line string) int64 {
	_, after, ok := strings.Cut(line, " key-")
	if !ok {
		return 0
	}
	end := strings.IndexFunc(after, func(r rune) bool { return r < '0' || r > '9' })
	if end < 0 {
		end = len(after)
	}
	id, _ := strconv.ParseInt(after[:end], 10, 64)
	return id
}
