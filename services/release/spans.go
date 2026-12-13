// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package release

import (
	"context"
	"errors"

	"gitea.dev/models/db"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/git"
	"gitea.dev/modules/logika"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// finishSpan closes span with okOutcome, or with the refusal an error of the caller's making is, or fails it.
func finishSpan(span trace.Span, okOutcome string, err error) {
	outcome := okOutcome
	if err != nil {
		switch {
		case errors.Is(err, util.ErrNotExist):
			outcome = "refused_not_found"
		case errors.Is(err, util.ErrAlreadyExist):
			outcome = "refused_exists"
		case errors.Is(err, util.ErrPermissionDenied):
			outcome = "refused_permission"
		case errors.Is(err, util.ErrInvalidArgument):
			outcome = "refused_invalid"
		default:
			outcome = "error"
			logika.Fail(span, err)
		}
	}
	span.SetAttributes(attribute.String("outcome", outcome))
	span.End()
}

// CreateRelease creates a release; a published one also creates its tag.
func CreateRelease(ctx context.Context, gitRepo *git.Repository, rel *repo_model.Release, attachmentUUIDs []string, msg string) (err error) {
	ctx, span := logika.Tracer.Start(ctx, "release_create", trace.WithAttributes(
		attribute.Int64("repo_id", rel.RepoID),
		attribute.Int64("actor_user_id", rel.PublisherID),
		attribute.String("release_tag_name", rel.TagName),
		attribute.Bool("release_is_draft", rel.IsDraft),
		attribute.Bool("release_is_prerelease", rel.IsPrerelease),
		attribute.Int("release_attachments_requested", len(attachmentUUIDs)),
	))
	defer func() {
		if err == nil {
			span.SetAttributes(
				attribute.Int64("release_id", rel.ID),
				attribute.Bool("release_tag_exists_after", gitRepo.IsTagExist(ctx, rel.TagName)),
			)
		}
		finishSpan(span, "created", err)
	}()
	return createRelease(ctx, gitRepo, rel, attachmentUUIDs, msg)
}

// CreateNewTag creates a tag with its tag-only release record.
func CreateNewTag(ctx context.Context, doer *user_model.User, repo *repo_model.Repository, commit, tagName, msg string) (err error) {
	ctx, span := logika.Tracer.Start(ctx, "release_tag_create", trace.WithAttributes(
		attribute.Int64("repo_id", repo.ID),
		attribute.Int64("actor_user_id", doer.ID),
		attribute.String("release_tag_name", tagName),
	))
	defer func() {
		if err == nil {
			if gitRepo, closer, openErr := git.RepositoryFromContextOrOpen(ctx, repo); openErr == nil {
				span.SetAttributes(attribute.Bool("release_tag_exists_after", gitRepo.IsTagExist(ctx, tagName)))
				closer.Close()
			}
		}
		finishSpan(span, "created", err)
	}()
	return createNewTag(ctx, doer, repo, commit, tagName, msg)
}

// DeleteReleaseByID deletes a release, and its tag when delTag is set.
func DeleteReleaseByID(ctx context.Context, repo *repo_model.Repository, rel *repo_model.Release, doer *user_model.User, delTag bool) (err error) {
	ctx, span := logika.Tracer.Start(ctx, "release_delete", trace.WithAttributes(
		attribute.Int64("repo_id", repo.ID),
		attribute.Int64("release_id", rel.ID),
		attribute.Int64("actor_user_id", doer.ID),
		attribute.String("release_tag_name", rel.TagName),
		attribute.Bool("release_delete_tag", delTag),
	))
	defer func() {
		if err == nil {
			remaining, countErr := db.GetEngine(ctx).ID(rel.ID).Count(new(repo_model.Release))
			if countErr == nil {
				span.SetAttributes(attribute.Int64("release_rows_after", remaining))
			}
			if gitRepo, closer, openErr := git.RepositoryFromContextOrOpen(ctx, repo); openErr == nil {
				span.SetAttributes(attribute.Bool("release_tag_exists_after", gitRepo.IsTagExist(ctx, rel.TagName)))
				closer.Close()
			}
		}
		finishSpan(span, "deleted", err)
	}()
	return deleteReleaseByID(ctx, repo, rel, doer, delTag)
}
