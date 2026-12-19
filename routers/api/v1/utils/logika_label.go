// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package utils

import (
	issues_model "gitea.dev/models/issues"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
)

// LogLabel logs the label's scope and archived state; suffix "_after" reads it back from the database.
func LogLabel(ctx *context.APIContext, l *issues_model.Label, suffix string) {
	if suffix == "_after" {
		stored, err := issues_model.GetLabelByID(ctx, l.ID)
		if err != nil {
			CurrentAPISpan(ctx).Fail(err)
			return
		}
		l = stored
	}
	LogCurrentAPIAttrs(ctx,
		attribute.Int64("label_id", l.ID),
		attribute.Int64("label_repo_id"+suffix, l.RepoID),
		attribute.Int64("label_org_id"+suffix, l.OrgID),
		attribute.Bool("label_is_archived"+suffix, l.IsArchived()),
	)
}

// LogLabelDeleted logs whether a label with the deleted id is still stored.
func LogLabelDeleted(ctx *context.APIContext, id int64) {
	_, err := issues_model.GetLabelByID(ctx, id)
	if err != nil && !issues_model.IsErrLabelNotExist(err) {
		CurrentAPISpan(ctx).Fail(err)
		return
	}
	LogCurrentAPIAttrs(ctx, attribute.Int64("label_id", id), attribute.Bool("label_exists_after", err == nil))
}
