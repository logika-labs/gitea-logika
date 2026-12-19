// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package files

import (
	"context"
	"errors"

	git_model "gitea.dev/models/git"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/modules/git"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/services/repository/files")

func failSpan(span trace.Span, err error) {
	span.RecordError(err)
	span.SetStatus(codes.Error, err.Error())
}

// endPatchSpan closes the span of a patch or cherry-pick, the refusals being the errors gitPatchPrepare returns for the request
func endPatchSpan(ctx context.Context, span trace.Span, repo *repo_model.Repository, opts *ApplyDiffPatchOptions, conflict bool, err error) {
	outcome := "failed"
	switch {
	case err == nil:
		outcome = "done"
		if after, err := git.GetBranchCommitID(ctx, repo, opts.NewBranch); err == nil {
			span.SetAttributes(attribute.String("new_branch_sha_after", after))
		}
	case conflict:
		outcome = "refused_conflict"
	case errors.As(err, new(repo_model.ErrRepoIsArchived)):
		outcome = "refused_archived"
	case errors.As(err, new(git_model.ErrBranchNotExist)):
		outcome = "refused_branch_missing"
	case errors.As(err, new(git_model.ErrBranchAlreadyExists)):
		outcome = "refused_branch_exists"
	case errors.As(err, new(ErrUserCannotCommit)):
		outcome = "refused_protected"
	case errors.As(err, new(ErrCommitIDDoesNotMatch)):
		outcome = "refused_stale"
	default:
		failSpan(span, err)
	}
	span.SetAttributes(attribute.String("outcome", outcome), attribute.String("old_branch", opts.OldBranch), attribute.String("new_branch", opts.NewBranch))
	span.End()
}
