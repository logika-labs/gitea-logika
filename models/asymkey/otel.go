// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package asymkey

import (
	"context"
	"strings"

	"gitea.dev/models/db"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"xorm.io/builder"
)

var tracer = otel.Tracer("gitea.dev/models/asymkey")

// endOutcome ends the span with its outcome; a refusal of the client's input is no error of ours.
func endOutcome(span trace.Span, outcome string, err error) {
	span.SetAttributes(attribute.String("outcome", outcome))
	if err != nil && !strings.HasPrefix(outcome, "refused") {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.End()
}

func keyOutcome(err error, success string) string {
	switch {
	case err == nil:
		return success
	case IsErrKeyAlreadyExist(err):
		return "refused_fingerprint_used"
	case IsErrKeyNameAlreadyUsed(err):
		return "refused_name_used"
	case IsErrGPGKeyIDAlreadyUsed(err):
		return "refused_key_id_used"
	case IsErrGPGInvalidTokenSignature(err), IsErrSSHInvalidTokenSignature(err):
		return "refused_bad_signature"
	case IsErrKeyNotExist(err), IsErrGPGKeyNotExist(err):
		return "refused_unknown_key"
	case IsErrGPGKeyParsing(err), IsErrGPGNoEmailFound(err):
		return "refused_invalid_key"
	}
	return "failed"
}

// setStoredPublicKeyAttrs reads the SSH key back, so rules see what was written rather than what was meant.
func setStoredPublicKeyAttrs(ctx context.Context, span trace.Span, id int64) {
	stored, has, err := db.Get[PublicKey](ctx, builder.Eq{"id": id})
	if err != nil || !has {
		return
	}
	sameFingerprint, err := db.GetEngine(ctx).Where("fingerprint = ?", stored.Fingerprint).Count(new(PublicKey))
	if err != nil {
		return
	}
	span.SetAttributes(
		attribute.Int64("key_id", stored.ID),
		attribute.Int64("key_owner_id_after", stored.OwnerID),
		attribute.Int("ssh_key_type_after", int(stored.Type)),
		attribute.Int("ssh_key_mode_after", int(stored.Mode)),
		attribute.Bool("ssh_key_verified_after", stored.Verified),
		attribute.Int64("ssh_key_fingerprint_rows_after", sameFingerprint),
	)
}
