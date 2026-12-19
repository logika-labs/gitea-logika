// Copyright 2025 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package automergequeue

import (
	"context"
	"errors"
	"strconv"

	issues_model "gitea.dev/models/issues"
	"gitea.dev/modules/git"
	"gitea.dev/modules/log"
	"gitea.dev/modules/queue"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/services/automergequeue")

// AutoMergeItem is for the unique queue, so the item type can't be JSON which doesn't have deterministic key order.
// Since the queue is a unique queue, the item must contain commit ID, otherwise the new commit ID will be ignored.
type AutoMergeItem string

var AutoMergeQueue *queue.WorkerPoolQueue[AutoMergeItem]

var AddToQueue = func(item AutoMergeItem) {
	if err := AutoMergeQueue.Push(item); err != nil && !errors.Is(err, queue.ErrAlreadyInQueue) {
		log.Error("Error adding %v to the automerge queue: %v", item, err)
	}
}

func StartAutoMergeCheckByPullCommit(pullID int64, commitID string) {
	AddToQueue(AutoMergeItem("pr:" + strconv.FormatInt(pullID, 10) + ":" + commitID))
}

func StartAutoMergeCheckByPullHead(ctx context.Context, pull *issues_model.PullRequest) {
	ctx, span := tracer.Start(ctx, "pull_auto_merge_enqueue", trace.WithAttributes(
		attribute.Int64("pull_id", pull.ID),
		attribute.Int64("repo_id", pull.BaseRepoID),
	))
	defer span.End()
	fail := func(err error) {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		span.SetAttributes(attribute.String("outcome", "failed"))
	}
	if err := pull.LoadBaseRepo(ctx); err != nil {
		log.Error("LoadBaseRepo: %v", err)
		fail(err)
		return
	}

	gitRepo, err := git.OpenRepository(ctx, pull.BaseRepo)
	if err != nil {
		log.Error("OpenRepository: %v", err)
		fail(err)
		return
	}
	defer gitRepo.Close()

	commitID, err := gitRepo.GetRefCommitID(ctx, pull.GetGitHeadRefName())
	if err != nil {
		log.Error("GetRefCommitID: %v", err)
		fail(err)
		return
	}
	span.SetAttributes(attribute.String("head_sha", commitID), attribute.String("outcome", "queued"))
	StartAutoMergeCheckByPullCommit(pull.ID, commitID)
}
