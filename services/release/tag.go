// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package release

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"gitea.dev/models/db"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/modules/git/gitcmd"
	"gitea.dev/modules/graceful"
	"gitea.dev/modules/log"
	"gitea.dev/modules/queue"
	repo_module "gitea.dev/modules/repository"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"xorm.io/builder"
)

type TagSyncOptions struct {
	RepoID int64
}

// tagSyncQueue represents a queue to handle tag sync jobs.
var tagSyncQueue *queue.WorkerPoolQueue[*TagSyncOptions]

func handlerTagSync(items ...*TagSyncOptions) []*TagSyncOptions {
	for _, opts := range items {
		syncRepoTagsJob(graceful.GetManager().ShutdownContext(), opts.RepoID)
	}
	return nil
}

func syncRepoTagsJob(ctx context.Context, repoID int64) {
	ctx, span := tracer.Start(ctx, "repo_tag_sync_job", trace.WithNewRoot(), trace.WithAttributes(
		attribute.Int64("repo_id", repoID),
		attribute.Int64("tag_releases_before", countRows(ctx, "`release`", "repo_id = ? AND is_tag = ?", repoID, true)),
	))
	outcome := "failed"
	defer func() {
		span.SetAttributes(attribute.String("outcome", outcome))
		span.End()
	}()
	repo, err := repo_model.GetRepositoryByID(ctx, repoID)
	if repo_model.IsErrRepoNotExist(err) {
		log.Warn("syncRepoTags [%d]: repository is gone", repoID)
		outcome = "skipped_repo_missing"
		return
	} else if err != nil {
		log.Error("syncRepoTags [%d] failed: %v", repoID, err)
		failSpan(span, err)
		return
	}
	if err := repo_module.SyncRepoTags(ctx, repoID); err != nil {
		log.Error("syncRepoTags [%d] failed: %v", repoID, err)
		failSpan(span, err)
		return
	}
	outcome = "done"
	span.SetAttributes(attribute.Int64("tag_releases_after", countRows(ctx, "`release`", "repo_id = ? AND is_tag = ?", repoID, true)))
	tags, _, err := gitcmd.NewCommand("for-each-ref", "--format=%(refname:lstrip=2)", "refs/tags").WithRepo(repo).RunStdString(ctx)
	if err != nil {
		failSpan(span, err)
		return
	}
	var tagNames []string
	for name := range strings.SplitSeq(tags, "\n") {
		if name != "" {
			tagNames = append(tagNames, name)
		}
	}
	var releaseTags []string
	if err := db.GetEngine(ctx).Table("`release`").Where("repo_id = ?", repoID).Cols("tag_name").Find(&releaseTags); err != nil {
		failSpan(span, err)
		return
	}
	stored := make(map[string]bool, len(releaseTags))
	for _, t := range releaseTags {
		stored[t] = true
	}
	missing := 0
	for _, t := range tagNames {
		if !stored[t] {
			missing++
		}
	}
	span.SetAttributes(attribute.Int("tags_git_after", len(tagNames)), attribute.Int("repo_release_rows_after", len(releaseTags)), attribute.Int("tags_missing_release_after", missing))
}

func addRepoToTagSyncQueue(repoID int64) error {
	return tagSyncQueue.Push(&TagSyncOptions{
		RepoID: repoID,
	})
}

func initTagSyncQueue(ctx context.Context) error {
	tagSyncQueue = queue.CreateUniqueQueue(ctx, "tag_sync", handlerTagSync)
	if tagSyncQueue == nil {
		return errors.New("unable to create tag_sync queue")
	}
	go graceful.GetManager().RunWithCancel(tagSyncQueue)

	return nil
}

func AddAllRepoTagsToSyncQueue(ctx context.Context) error {
	if err := db.Iterate(ctx, builder.Eq{"is_empty": false}, func(ctx context.Context, repo *repo_model.Repository) error {
		return addRepoToTagSyncQueue(repo.ID)
	}); err != nil {
		return fmt.Errorf("run sync all tags failed: %v", err)
	}
	return nil
}
