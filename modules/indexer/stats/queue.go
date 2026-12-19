// Copyright 2020 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package stats

import (
	"errors"
	"fmt"

	repo_model "gitea.dev/models/repo"
	"gitea.dev/modules/graceful"
	"gitea.dev/modules/log"
	"gitea.dev/modules/queue"
	"gitea.dev/modules/setting"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/modules/indexer/stats")

// statsQueue represents a queue to handle repository stats updates
var statsQueue *queue.WorkerPoolQueue[int64]

func handler(items ...int64) []int64 {
	var done int64
	var errs []error
	ctx, span := tracer.Start(graceful.GetManager().ShutdownContext(), "repo_stats_update", trace.WithNewRoot(), trace.WithAttributes(
		attribute.Int64("index_batch_items", int64(len(items))),
	))
	defer func() {
		span.SetAttributes(
			attribute.Int64("index_batch_done", done),
			attribute.Int64("index_batch_failed", int64(len(errs))),
		)
		if err := errors.Join(errs...); err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()
	for _, opts := range items {
		if err := indexer.Index(ctx, opts); err != nil {
			errs = append(errs, fmt.Errorf("repo %d: %w", opts, err))
			if !setting.IsInTesting {
				log.Error("stats queue indexer.Index(%d) failed: %v", opts, err)
			}
			continue
		}
		done++
	}
	return nil
}

func initStatsQueue() error {
	statsQueue = queue.CreateUniqueQueue(graceful.GetManager().ShutdownContext(), "repo_stats_update", handler)
	if statsQueue == nil {
		return errors.New("unable to create repo_stats_update queue")
	}
	go graceful.GetManager().RunWithCancel(statsQueue)
	return nil
}

// UpdateRepoIndexer update a repository's entries in the indexer
func UpdateRepoIndexer(repo *repo_model.Repository) error {
	if err := statsQueue.Push(repo.ID); err != nil {
		if err != queue.ErrAlreadyInQueue {
			return err
		}
		log.Debug("Repo ID: %d already queued", repo.ID)
	}
	return nil
}
