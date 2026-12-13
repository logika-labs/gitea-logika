// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repository

import (
	"context"
	"fmt"

	git_model "gitea.dev/models/git"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/modules/git"
	"gitea.dev/modules/logika"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// UpdateRepoSize updates the repository size, calculating it using getDirectorySize
func UpdateRepoSize(ctx context.Context, repo *repo_model.Repository) (err error) {
	ctx, span := logika.Tracer.Start(ctx, "repo_size_recompute", trace.WithAttributes(
		attribute.Int64("repo_id", repo.ID), attribute.Int64("repo_git_size_before", repo.GitSize), attribute.Int64("repo_lfs_size_before", repo.LFSSize)))
	defer span.End()
	defer func() { logika.Fail(span, err) }()

	size, err := git.CalcRepositorySize(repo)
	if err != nil {
		return fmt.Errorf("updateSize: %w", err)
	}

	lfsSize, err := git_model.GetRepoLFSSize(ctx, repo.ID)
	if err != nil {
		return fmt.Errorf("updateSize: GetLFSMetaObjects: %w", err)
	}
	span.SetAttributes(attribute.Int64("repo_git_size_after", size), attribute.Int64("repo_lfs_size_after", lfsSize))

	return repo_model.UpdateRepoSize(ctx, repo.ID, size, lfsSize)
}
