// Copyright 2022 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package user

import (
	"context"

	"gitea.dev/models/db"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"xorm.io/builder"
)

func IncrUserRepoNum(ctx context.Context, userID int64) (err error) {
	ctx, span := tracer.Start(ctx, "user_repo_count_increase", trace.WithAttributes(attribute.Int64("user_id", userID)))
	defer func() { endSpan(span, err) }()
	before, _, err := db.Get[User](ctx, builder.Eq{"id": userID})
	if err != nil {
		return err
	}
	if _, err = db.GetEngine(ctx).Incr("num_repos").ID(userID).Update(new(User)); err != nil {
		return err
	}
	after, _, err := db.Get[User](ctx, builder.Eq{"id": userID})
	if before != nil && after != nil {
		span.SetAttributes(
			attribute.Int64("user_repo_count_before", int64(before.NumRepos)),
			attribute.Int64("user_repo_count_after", int64(after.NumRepos)),
		)
	}
	return err
}
