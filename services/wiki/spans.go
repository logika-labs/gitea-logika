// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package wiki

import (
	"context"
	"errors"

	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/logika"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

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

// updateWikiPage writes a new or changed wiki page and pushes it to the wiki repository.
func updateWikiPage(ctx context.Context, doer *user_model.User, repo *repo_model.Repository, oldWikiName, newWikiName WebPath, content, message string, isNew bool) (err error) {
	ctx, span := logika.Tracer.Start(ctx, "wiki_page_save", trace.WithAttributes(
		attribute.Int64("repo_id", repo.ID),
		attribute.Int64("actor_user_id", doer.ID),
		attribute.Bool("wiki_page_is_new", isNew),
		attribute.Bool("wiki_page_renamed", !isNew && oldWikiName != newWikiName),
		attribute.Int("wiki_page_content_length", len(content)),
		attribute.Bool("repo_is_archived", repo.IsArchived),
	))
	defer func() { finishSpan(span, "saved", err) }()
	return updateWikiPageAndPush(ctx, doer, repo, oldWikiName, newWikiName, content, message, isNew)
}

// DeleteWikiPage deletes a wiki page identified by its path.
func DeleteWikiPage(ctx context.Context, doer *user_model.User, repo *repo_model.Repository, wikiName WebPath) (err error) {
	ctx, span := logika.Tracer.Start(ctx, "wiki_page_delete", trace.WithAttributes(
		attribute.Int64("repo_id", repo.ID),
		attribute.Int64("actor_user_id", doer.ID),
		attribute.Bool("repo_is_archived", repo.IsArchived),
	))
	defer func() { finishSpan(span, "deleted", err) }()
	return deleteWikiPage(ctx, doer, repo, wikiName)
}
