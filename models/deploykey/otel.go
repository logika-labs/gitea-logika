// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package deploykey

import (
	"context"
	"errors"
	"strings"

	"gitea.dev/models/asymkey"
	"gitea.dev/models/db"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"xorm.io/builder"
)

var tracer = otel.Tracer("gitea.dev/models/deploykey")

// endOutcome ends the span with its outcome; a refusal of the client's input is no error of ours.
func endOutcome(span trace.Span, outcome string, err error) {
	span.SetAttributes(attribute.String("outcome", outcome))
	if err != nil && !strings.HasPrefix(outcome, "refused") {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.End()
}

func createOutcome(err error) string {
	switch {
	case err == nil:
		return "created"
	case IsErrDeployKeyNameAlreadyUsed(err):
		return "refused_name_used"
	case IsErrDeployKeyAlreadyExist(err):
		return "refused_key_used"
	case asymkey.IsErrKeyAlreadyExist(err):
		return "refused_key_used_by_user"
	case errors.Is(err, util.ErrInvalidArgument):
		return "refused_invalid_mode"
	}
	return "failed"
}

// setStoredKeyAttrs reads the deploy key back by id, so rules see what was written rather than what was meant.
func setStoredKeyAttrs(ctx context.Context, span trace.Span, id int64) {
	stored, has, err := db.Get[DeployKey](ctx, builder.Eq{"id": id})
	if err != nil || !has {
		return
	}
	span.SetAttributes(
		attribute.Int64("deploy_key_repo_id_after", stored.RepoID),
		attribute.Int("deploy_key_mode_after", int(stored.Mode)),
		attribute.Int("deploy_key_type_after", int(stored.KeyType)),
		attribute.Int("deploy_key_token_hash_length_after", len(stored.TokenHash)),
	)
}
