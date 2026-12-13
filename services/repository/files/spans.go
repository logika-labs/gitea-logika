// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package files

import (
	"context"
	"errors"

	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/logika"
	"gitea.dev/modules/structs"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// ChangeRepoFiles creates, updates or deletes files in one commit pushed to a branch.
func ChangeRepoFiles(ctx context.Context, repo *repo_model.Repository, doer *user_model.User, opts *ChangeRepoFilesOptions) (resp *structs.FilesResponse, err error) {
	ctx, span := logika.Tracer.Start(ctx, "repo_files_change", trace.WithAttributes(
		attribute.Int64("repo_id", repo.ID),
		attribute.Int64("actor_user_id", doer.ID),
		attribute.String("files_branch_old", opts.OldBranch),
		attribute.String("files_branch_new", opts.NewBranch),
		attribute.Int("files_requested", len(opts.Files)),
		attribute.Bool("files_force_push", opts.ForcePush),
		attribute.Bool("repo_is_archived", repo.IsArchived),
	))
	defer func() {
		outcome := "error"
		switch {
		case err == nil:
			outcome = "committed"
			if resp != nil && resp.Commit != nil {
				span.SetAttributes(attribute.String("files_commit_id", resp.Commit.SHA), attribute.Int("files_returned", len(resp.Files)))
			}
		case errors.Is(err, util.ErrNotExist):
			outcome = "refused_not_found"
		case errors.Is(err, util.ErrAlreadyExist):
			outcome = "refused_exists"
		case errors.Is(err, util.ErrPermissionDenied):
			outcome = "refused_permission"
		case errors.Is(err, util.ErrInvalidArgument), errors.Is(err, util.ErrUnprocessableContent), errors.Is(err, util.ErrContentTooLarge):
			outcome = "refused_invalid"
		default:
			logika.Fail(span, err)
		}
		span.SetAttributes(attribute.String("outcome", outcome))
		span.End()
	}()
	return changeRepoFiles(ctx, repo, doer, opts)
}
