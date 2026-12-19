// Copyright 2022 The Gitea Authors.
// All rights reserved.
// SPDX-License-Identifier: MIT

package pull

import (
	"context"
	"errors"

	issues_model "gitea.dev/models/issues"
	access_model "gitea.dev/models/perm/access"
	unit_model "gitea.dev/models/unit"
	user_model "gitea.dev/models/user"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

var ErrUserHasNoPermissionForAction = errors.New("user not allowed to do this action")

// SetAllowEdits allow edits from maintainers to PRs
func SetAllowEdits(ctx context.Context, doer *user_model.User, pr *issues_model.PullRequest, allow bool) (err error) {
	ctx, span := tracer.Start(ctx, "pull_allow_edits_set", trace.WithAttributes(
		attribute.Int64("actor_id", idOf(doer)),
		attribute.Int64("pull_id", pr.ID),
		attribute.Bool("allow_maintainer_edit", allow),
		attribute.Bool("actor_is_poster", doer != nil && pr.Issue.IsPoster(doer.ID)),
		attribute.Int64("pr_poster_id", pr.Issue.PosterID),
	))
	outcome := "failed"
	defer func() {
		if err == nil {
			outcome = "done"
			span.SetAttributes(attribute.Bool("allow_maintainer_edit_after", readBool(ctx, "pull_request", "allow_maintainer_edit", pr.ID)))
		} else if outcome == "failed" {
			failSpan(span, err)
		}
		span.SetAttributes(attribute.String("outcome", outcome))
		span.End()
	}()
	if doer == nil || !pr.Issue.IsPoster(doer.ID) {
		outcome = "refused_not_poster"
		return ErrUserHasNoPermissionForAction
	}

	if err := pr.LoadHeadRepo(ctx); err != nil {
		return err
	}

	permission, err := access_model.GetDoerRepoPermission(ctx, pr.HeadRepo, doer)
	if err != nil {
		return err
	}

	span.SetAttributes(attribute.Bool("actor_can_write_head_code", permission.CanWrite(unit_model.TypeCode)), attribute.Int("actor_head_code_access_mode", int(permission.UnitAccessMode(unit_model.TypeCode))))
	if !permission.CanWrite(unit_model.TypeCode) {
		outcome = "refused_permission"
		return ErrUserHasNoPermissionForAction
	}

	pr.AllowMaintainerEdit = allow
	return issues_model.UpdateAllowEdits(ctx, pr)
}
