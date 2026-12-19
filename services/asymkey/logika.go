// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package asymkey

import (
	"bufio"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	asymkey_model "gitea.dev/models/asymkey"
	"gitea.dev/models/db"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/git"
	"gitea.dev/modules/setting"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"xorm.io/builder"
)

var tracer = otel.Tracer("gitea.dev/services/asymkey")

func endSpan(span trace.Span, err error) {
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.End()
}

// signDecision logs whether Gitea signs a commit it makes, with the rules and the values each rule read.
type signDecision struct {
	span trace.Span
}

func startSignDecision(ctx context.Context, action string, configured []string, rules []signingMode, u *user_model.User, signingKey *git.SigningKey) (context.Context, *signDecision) {
	parsed := make([]string, 0, len(rules))
	for _, r := range rules {
		parsed = append(parsed, string(r))
	}
	var actorID int64
	if u != nil {
		actorID = u.ID
	}
	ctx, span := tracer.Start(ctx, "commit_sign_decide", trace.WithAttributes(
		attribute.String("sign_action", action),
		attribute.StringSlice("sign_rules_configured", configured),
		attribute.StringSlice("sign_rules", parsed),
		attribute.Int64("actor_id", actorID),
		attribute.Bool("signing_key_present", signingKey != nil),
	))
	return ctx, &signDecision{span: span}
}

func (d *signDecision) note(attrs ...attribute.KeyValue) {
	d.span.SetAttributes(attrs...)
}

func (d *signDecision) end(sign bool, err error) {
	outcome := "sign"
	var wontSign *ErrWontSign
	switch {
	case errors.As(err, &wontSign):
		outcome, err = "wont_sign_"+string(wontSign.Reason), nil
	case err != nil:
		outcome = "failed"
	case !sign:
		outcome = "wont_sign"
	}
	d.span.SetAttributes(attribute.String("outcome", outcome))
	endSpan(d.span, err)
}

// rewriteAuthorizedFile logs one rewrite of an OpenSSH authorized file, counting the gitea entries it ended up with apart from the writer.
func rewriteAuthorizedFile(ctx context.Context, kind, fileName string, enabled bool, keyCond builder.Cond, rewrite func() error) (err error) {
	ctx, span := tracer.Start(ctx, "ssh_authorized_file_rewrite", trace.WithAttributes(
		attribute.String("ssh_file_kind", kind),
	))
	outcome := "failed"
	defer func() {
		if outcome == "rewritten" {
			stored, countErr := db.GetEngine(ctx).Where(keyCond).Count(new(asymkey_model.PublicKey))
			if countErr == nil {
				span.SetAttributes(attribute.Int64("ssh_keys_stored", stored))
			}
			if written, countErr := countAuthorizedEntries(filepath.Join(setting.SSH.RootPath, fileName)); countErr == nil {
				span.SetAttributes(attribute.Int64("ssh_keys_written", written))
			}
		}
		span.SetAttributes(attribute.String("outcome", outcome))
		endSpan(span, err)
	}()
	if !enabled {
		outcome = "skipped_not_managed"
		return nil
	}
	if err = rewrite(); err != nil {
		return err
	}
	outcome = "rewritten"
	return nil
}

func countAuthorizedEntries(fPath string) (int64, error) {
	f, err := os.Open(fPath)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	var n int64
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		if strings.HasPrefix(scanner.Text(), asymkey_model.AuthorizedStringCommentPrefix) {
			n++
		}
	}
	return n, scanner.Err()
}

func commitSignatureFormat(c *git.Commit) string {
	switch {
	case c.Signature == nil:
		return "none"
	case strings.HasPrefix(c.Signature.Signature, "-----BEGIN SSH SIGNATURE-----"):
		return "ssh"
	default:
		return "gpg"
	}
}

// logCommitVerification logs what a verification found: the committer account, the key that verified and whose it is
func logCommitVerification(span trace.Span, c *git.Commit, committerID int64, v *asymkey_model.CommitVerification) {
	if v == nil {
		return
	}
	reason := v.Reason
	if v.Verified {
		reason = "verified" // a verified reason names the signer and key
	}
	var keyOwnerID, signerID int64 = -1, -1
	keyKind := "none"
	switch {
	case v.SigningSSHKey != nil:
		keyKind, keyOwnerID = "ssh", v.SigningSSHKey.OwnerID
	case v.SigningKey != nil && v.SigningKey.ID != 0:
		keyKind, keyOwnerID = "gpg", v.SigningKey.OwnerID
	case v.SigningKey != nil:
		keyKind, keyOwnerID = "gpg_unstored", 0
	}
	if v.SigningUser != nil {
		signerID = v.SigningUser.ID
	}
	span.SetAttributes(
		attribute.Int64("commit_committer_user_id", committerID),
		attribute.Bool("commit_verified", v.Verified),
		attribute.Bool("commit_verification_warning", v.Warning),
		attribute.String("commit_verification_reason", reason),
		attribute.String("commit_signing_key_kind", keyKind),
		attribute.Int64("commit_signing_key_owner_id", keyOwnerID),
		attribute.Int64("commit_signing_user_id", signerID),
		attribute.Bool("commit_signing_email_is_committer", v.SigningEmail != "" && strings.EqualFold(v.SigningEmail, c.Committer.Email)),
	)
}
