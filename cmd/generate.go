// Copyright 2016 The Gogs Authors. All rights reserved.
// Copyright 2016 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gitea.dev/modules/generate"
	"gitea.dev/modules/ssh"
	"gitea.dev/modules/util"

	"github.com/mattn/go-isatty"
	"github.com/urfave/cli/v3"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	gossh "golang.org/x/crypto/ssh"
)

func newGenerateCommand() *cli.Command {
	return &cli.Command{
		Name:  "generate",
		Usage: "Generate Gitea's secrets/keys/tokens",
		Commands: []*cli.Command{
			newGenerateSecretCommand(),
			newGenerateSSHCommand(),
		},
	}
}

func newGenerateSecretCommand() *cli.Command {
	return &cli.Command{
		Name:  "secret",
		Usage: "Generate a secret token",
		Commands: []*cli.Command{
			newGenerateInternalTokenCommand(),
			newGenerateLfsJWTSecretCommand(),
			newGenerateSecretKeyCommand(),
		},
	}
}

func newGenerateSSHCommand() *cli.Command {
	return &cli.Command{
		Name:  "ssh",
		Usage: "Generate ssh keys",
		Commands: []*cli.Command{
			newGenerateSSHKeyCommand(),
			newGenerateSSHHostKeysCommand(),
		},
	}
}

func newGenerateInternalTokenCommand() *cli.Command {
	return &cli.Command{
		Name:   "INTERNAL_TOKEN",
		Usage:  "Generate a new INTERNAL_TOKEN",
		Action: runGenerateInternalToken,
	}
}

func newGenerateLfsJWTSecretCommand() *cli.Command {
	return &cli.Command{
		Name:    "JWT_SECRET",
		Aliases: []string{"LFS_JWT_SECRET"},
		Usage:   "Generate a new JWT_SECRET",
		Action:  runGenerateLfsJwtSecret,
	}
}

func newGenerateSecretKeyCommand() *cli.Command {
	return &cli.Command{
		Name:   "SECRET_KEY",
		Usage:  "Generate a new SECRET_KEY",
		Action: runGenerateSecretKey,
	}
}

func newGenerateSSHKeyCommand() *cli.Command {
	return &cli.Command{
		Name:  "key",
		Usage: "Generate a new ssh key",
		Flags: []cli.Flag{
			&cli.IntFlag{Name: "bits", Aliases: []string{"b"}, Usage: "Number of bits in the key, ignored when key is ed25519"},
			&cli.StringFlag{Name: "type", Aliases: []string{"t"}, Value: "ed25519", Usage: "Specifies the type of key to create."},
			&cli.StringFlag{Name: "file", Aliases: []string{"f"}, Usage: "Specifies the path or base directory for the key file", Required: true},
		},
		Action: runGenerateKeyPair,
	}
}

func newGenerateSSHHostKeysCommand() *cli.Command {
	return &cli.Command{
		Name:  "host-keys",
		Usage: "Generate host keys of all default key types (rsa, ecdsa, and ed25519) if they do not already exist.",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "dir", Aliases: []string{"d"}, Usage: "Specifies the base directory for the key files", Required: true},
		},
		Action: runGenerateHostKey,
	}
}

// secretSpan logs a printed secret by its shape, never its value
func secretSpan(ctx context.Context, kind string) (context.Context, trace.Span) {
	return tracer.Start(ctx, "generate_secret", trace.WithAttributes(attribute.String("secret_kind", kind)))
}

func runGenerateInternalToken(ctx context.Context, c *cli.Command) (err error) {
	_, span := secretSpan(ctx, "internal_token")
	defer func() { endSpan(span, "", err) }()
	internalToken, err := generate.NewInternalToken()
	if err != nil {
		return err
	}
	span.SetAttributes(attribute.Int64("secret_length", int64(len(internalToken))), attribute.Int64("secret_jwt_parts", int64(len(strings.Split(internalToken, ".")))))

	cprintf(c, "%s", internalToken)

	if isatty.IsTerminal(os.Stdout.Fd()) {
		cprintf(c, "\n")
	}

	return nil
}

func runGenerateLfsJwtSecret(ctx context.Context, c *cli.Command) (err error) {
	_, span := secretSpan(ctx, "lfs_jwt_secret")
	defer func() { endSpan(span, "", err) }()
	_, jwtSecretBase64 := generate.NewJwtSecretWithBase64()
	decoded, decodeErr := base64.RawURLEncoding.DecodeString(jwtSecretBase64)
	if decodeErr != nil {
		span.RecordError(decodeErr)
	}
	span.SetAttributes(attribute.Int64("secret_length", int64(len(jwtSecretBase64))), attribute.Int64("secret_decoded_bytes", int64(len(decoded))))
	cprintf(c, "%s", jwtSecretBase64)

	if isatty.IsTerminal(os.Stdout.Fd()) {
		cprintf(c, "\n")
	}

	return nil
}

func runGenerateSecretKey(ctx context.Context, c *cli.Command) (err error) {
	_, span := secretSpan(ctx, "secret_key")
	defer func() { endSpan(span, "", err) }()
	secretKey, err := generate.NewSecretKey()
	if err != nil {
		return err
	}
	span.SetAttributes(attribute.Int64("secret_length", int64(len(secretKey))))

	// codeql[disable-next-line=go/clear-text-logging]
	cprintf(c, "%s", secretKey)

	if isatty.IsTerminal(os.Stdout.Fd()) {
		cprintf(c, "\n")
	}

	return nil
}

// hostKeyFilesPresent counts the key pairs of the given types found in dir, private and public both
func hostKeyFilesPresent(dir string, keyTypes ...generate.SSHKeyType) int64 {
	var n int64
	for _, t := range keyTypes {
		p := filepath.Join(dir, "gitea."+string(t))
		_, errPriv := os.Stat(p)
		_, errPub := os.Stat(p + ".pub")
		if errPriv == nil && errPub == nil {
			n++
		}
	}
	return n
}

var defaultHostKeyTypes = []generate.SSHKeyType{generate.SSHKeyRSA, generate.SSHKeyECDSA, generate.SSHKeyED25519}

func runGenerateHostKey(ctx context.Context, c *cli.Command) (err error) {
	file := c.String("dir")
	_, span := tracer.Start(ctx, "generate_ssh_host_keys", trace.WithAttributes(
		attribute.Int64("host_keys_present_before", hostKeyFilesPresent(file, defaultHostKeyTypes...)),
		attribute.Int64("host_key_types_expected", int64(len(defaultHostKeyTypes))),
	))
	var outcome string
	defer func() {
		span.SetAttributes(attribute.Int64("host_keys_present_after", hostKeyFilesPresent(file, defaultHostKeyTypes...)))
		endSpan(span, outcome, err)
	}()
	info, err := os.Stat(file)
	span.SetAttributes(attribute.Bool("host_key_dir_existed", err == nil))
	if errors.Is(err, os.ErrNotExist) {
		if err = os.MkdirAll(file, 0o644); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else if !info.IsDir() {
		outcome = "refused_not_a_directory"
		return util.NewInvalidArgumentErrorf("file already exists and is not a directory")
	}
	fmt.Fprintf(c.Writer, "Generating host keys in %s\n", file)
	_, err = ssh.InitDefaultHostKeys(file)
	return err
}

func runGenerateKeyPair(ctx context.Context, c *cli.Command) (err error) {
	file := c.String("file")
	keyType := c.String("type")
	_, span := tracer.Start(ctx, "generate_ssh_key_pair", trace.WithAttributes(
		attribute.String("ssh_key_type_requested", keyType),
		attribute.Int64("ssh_key_bits_requested", int64(c.Int("bits"))),
	))
	var outcome string
	defer func() {
		if outcome == "" && err == nil {
			setWrittenKeyPair(span, file)
		} else if err != nil && outcome == "" {
			outcome = refusalOf(err)
		}
		endSpan(span, outcome, err)
	}()

	fmt.Fprintf(c.Writer, "Generating public/private %s key pair.\n", keyType)

	// Check if file exists to prevent overwriting
	_, statErr := os.Stat(file)
	span.SetAttributes(attribute.Bool("ssh_key_file_existed", statErr == nil))
	if statErr == nil {
		confirmed := confirm(c.Reader, c.Writer, "%s already exists.\nOverwrite (y/n)? ", file)
		span.SetAttributes(attribute.Bool("ssh_key_overwrite_confirmed", confirmed))
		if !confirmed {
			cprintln(c, "Aborting")
			outcome = "skipped_not_confirmed"
			return nil
		}
	}
	bits := c.Int("bits")
	err = ssh.GenKeyPair(file, generate.SSHKeyType(keyType), bits)
	if err == nil {
		cprintf(c, "Your SSH key has been saved in %s\n", file)
	}
	return err
}

// setWrittenKeyPair logs the key pair as read back from disk, apart from what the generator returned
func setWrittenKeyPair(span trace.Span, file string) {
	pubBytes, err := os.ReadFile(file + ".pub")
	if err != nil {
		span.RecordError(err)
		return
	}
	pub, _, _, _, err := gossh.ParseAuthorizedKey(pubBytes)
	if err != nil {
		span.RecordError(err)
		return
	}
	attrs := []attribute.KeyValue{attribute.String("ssh_key_type_written", pub.Type())}
	if cpk, ok := pub.(gossh.CryptoPublicKey); ok {
		if rk, ok := cpk.CryptoPublicKey().(*rsa.PublicKey); ok {
			attrs = append(attrs, attribute.Int64("ssh_key_bits_written", int64(rk.N.BitLen())))
		}
	}
	_, privErr := os.Stat(file)
	attrs = append(attrs, attribute.Bool("ssh_key_private_written", privErr == nil))
	span.SetAttributes(attrs...)
}
