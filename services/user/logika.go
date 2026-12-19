// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package user

import (
	"context"
	"strings"

	"gitea.dev/models/db"
	user_model "gitea.dev/models/user"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/services/user")

func endSpan(span trace.Span, err error) {
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.End()
}

// countAdmins counts the site administrators apart from the code under judgement, for the "always one admin" promise.
func countAdmins(ctx context.Context) int64 {
	n, err := db.GetEngine(ctx).Where("is_admin = ?", true).Count(new(user_model.User))
	if err != nil {
		return -1
	}
	return n
}

// countUsersNamed counts the accounts other than excludeID holding the name, apart from the rename's own check
func countUsersNamed(ctx context.Context, name string, excludeID int64) (int64, error) {
	return db.GetEngine(ctx).Where("lower_name = ? AND id <> ?", strings.ToLower(name), excludeID).Count(new(user_model.User))
}
