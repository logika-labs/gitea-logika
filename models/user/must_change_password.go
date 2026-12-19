// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package user

import (
	"context"
	"strings"

	"gitea.dev/models/db"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"xorm.io/builder"
)

func SetMustChangePassword(ctx context.Context, all, mustChangePassword bool, include, exclude []string) (n int64, err error) {
	ctx, span := tracer.Start(ctx, "user_must_change_password_set", trace.WithAttributes(
		attribute.Bool("user_must_change_password_requested", mustChangePassword),
		attribute.Bool("users_all", all),
		attribute.Int64("users_included", int64(len(include))),
		attribute.Int64("users_excluded", int64(len(exclude))),
	))
	defer func() { endSpan(span, err) }()
	sliceTrimSpaceDropEmpty := func(input []string) []string {
		output := make([]string, 0, len(input))
		for _, in := range input {
			in = strings.ToLower(strings.TrimSpace(in))
			if in == "" {
				continue
			}
			output = append(output, in)
		}
		return output
	}

	var cond builder.Cond

	// Only include the users where something changes to get an accurate count
	cond = builder.Neq{"must_change_password": mustChangePassword}

	if !all {
		include = sliceTrimSpaceDropEmpty(include)
		if len(include) == 0 {
			return 0, util.ErrorWrap(util.ErrInvalidArgument, "no users to include provided")
		}

		cond = cond.And(builder.In("lower_name", include))
	}

	exclude = sliceTrimSpaceDropEmpty(exclude)
	if len(exclude) > 0 {
		cond = cond.And(builder.NotIn("lower_name", exclude))
	}

	scope := builder.NewCond()
	if !all {
		scope = scope.And(builder.In("lower_name", include))
	}
	if len(exclude) > 0 {
		scope = scope.And(builder.NotIn("lower_name", exclude))
	}
	n, err = db.GetEngine(ctx).Where(cond).MustCols("must_change_password").Update(&User{MustChangePassword: mustChangePassword})
	if err != nil {
		return n, err
	}
	left, err := db.GetEngine(ctx).Where(scope).And(builder.Neq{"must_change_password": mustChangePassword}).Count(new(User))
	span.SetAttributes(
		attribute.Int64("rows_updated", n),
		attribute.Int64("users_in_scope_left_unchanged", left),
	)
	return n, err
}
