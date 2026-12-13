// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package commitstatus

import (
	"context"
	"errors"

	git_model "gitea.dev/models/git"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/logika"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// CreateCommitStatus records a status for a commit; the pull requests and branch protections read it.
func CreateCommitStatus(ctx context.Context, repo *repo_model.Repository, creator *user_model.User, sha string, status *git_model.CommitStatus) (err error) {
	ctx, span := logika.Tracer.Start(ctx, "commit_status_create", trace.WithAttributes(
		attribute.Int64("repo_id", repo.ID),
		attribute.Int64("actor_user_id", creator.ID),
		attribute.Int("commit_status_sha_length", len(sha)),
		attribute.String("commit_status_state", string(status.State)),
		attribute.String("commit_status_context", status.Context),
	))
	defer func() {
		outcome := "created"
		switch {
		case err == nil:
		case errors.Is(err, util.ErrNotExist), errors.Is(err, util.ErrInvalidArgument):
			outcome = "refused_invalid"
		default:
			outcome = "error"
			logika.Fail(span, err)
		}
		span.SetAttributes(attribute.String("outcome", outcome))
		span.End()
	}()
	return createCommitStatus(ctx, repo, creator, sha, status)
}
