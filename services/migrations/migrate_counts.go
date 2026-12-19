// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package migrations

import (
	"context"

	"gitea.dev/models/db"
	issues_model "gitea.dev/models/issues"
	repo_model "gitea.dev/models/repo"
	base "gitea.dev/modules/migration"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/services/migrations")

// migrateCounts counts, per kind, the items the downloader gave and the uploader took in one migration
type migrateCounts struct {
	topicsFetched, topicsUploaded         int64
	milestonesFetched, milestonesUploaded int64
	labelsFetched, labelsUploaded         int64
	releasesFetched, releasesUploaded     int64
	issuesFetched, issuesUploaded         int64
	issuesDuplicate                       int64
	pullsFetched, pullsUploaded           int64
	pullsDuplicate                        int64
	pullsUnchecked                        int64
	commentsFetched, commentsUploaded     int64
	reviewsFetched, reviewsUploaded       int64
	unsupported                           []string
}

type migrateCountsKey struct{}

func migrateCountsFrom(ctx context.Context) *migrateCounts {
	if c, ok := ctx.Value(migrateCountsKey{}).(*migrateCounts); ok {
		return c
	}
	return &migrateCounts{}
}

func uploaderKind(uploader base.Uploader) string {
	switch uploader.(type) {
	case *GiteaLocalUploader:
		return "gitea"
	case *RepositoryDumper:
		return "dump"
	}
	return "other"
}

func (c *migrateCounts) endTransfer(span trace.Span, err error) {
	outcome := "done"
	if err != nil {
		outcome = "failed"
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.SetAttributes(
		attribute.String("outcome", outcome),
		attribute.Int64("migrate_topics_fetched", c.topicsFetched),
		attribute.Int64("migrate_topics_uploaded", c.topicsUploaded),
		attribute.Int64("migrate_milestones_fetched", c.milestonesFetched),
		attribute.Int64("migrate_milestones_uploaded", c.milestonesUploaded),
		attribute.Int64("migrate_labels_fetched", c.labelsFetched),
		attribute.Int64("migrate_labels_uploaded", c.labelsUploaded),
		attribute.Int64("migrate_releases_fetched", c.releasesFetched),
		attribute.Int64("migrate_releases_uploaded", c.releasesUploaded),
		attribute.Int64("migrate_issues_fetched", c.issuesFetched),
		attribute.Int64("migrate_issues_duplicate", c.issuesDuplicate),
		attribute.Int64("migrate_issues_uploaded", c.issuesUploaded),
		attribute.Int64("migrate_pulls_fetched", c.pullsFetched),
		attribute.Int64("migrate_pulls_duplicate", c.pullsDuplicate),
		attribute.Int64("migrate_pulls_uploaded", c.pullsUploaded),
		attribute.Int64("migrate_pulls_unchecked", c.pullsUnchecked),
		attribute.Int64("migrate_comments_fetched", c.commentsFetched),
		attribute.Int64("migrate_comments_uploaded", c.commentsUploaded),
		attribute.Int64("migrate_reviews_fetched", c.reviewsFetched),
		attribute.Int64("migrate_reviews_uploaded", c.reviewsUploaded),
		attribute.StringSlice("migrate_unsupported_kinds", c.unsupported),
	)
	span.End()
}

// logStored counts, apart from the uploader, what the migrated repository holds, beside what was uploaded
func (c *migrateCounts) logStored(ctx context.Context, span trace.Span, repo *repo_model.Repository) {
	span.SetAttributes(
		attribute.Int64("migrate_issues_uploaded", c.issuesUploaded),
		attribute.Int64("migrate_pulls_uploaded", c.pullsUploaded),
		attribute.Int64("migrate_releases_uploaded", c.releasesUploaded),
		attribute.Int64("migrate_labels_uploaded", c.labelsUploaded),
		attribute.Int64("migrate_milestones_uploaded", c.milestonesUploaded),
	)
	e := db.GetEngine(ctx)
	if n, err := e.Where("repo_id = ? AND is_pull = ?", repo.ID, false).Count(new(issues_model.Issue)); err == nil {
		span.SetAttributes(attribute.Int64("migrate_issues_stored", n))
	}
	if n, err := e.Where("repo_id = ? AND is_pull = ?", repo.ID, true).Count(new(issues_model.Issue)); err == nil {
		span.SetAttributes(attribute.Int64("migrate_pulls_stored", n))
	}
	if n, err := e.Where("repo_id = ? AND is_tag = ?", repo.ID, false).Count(new(repo_model.Release)); err == nil {
		span.SetAttributes(attribute.Int64("migrate_releases_stored", n))
	}
	if n, err := e.Where("repo_id = ?", repo.ID).Count(new(issues_model.Label)); err == nil {
		span.SetAttributes(attribute.Int64("migrate_labels_stored", n))
	}
	if n, err := e.Where("repo_id = ?", repo.ID).Count(new(issues_model.Milestone)); err == nil {
		span.SetAttributes(attribute.Int64("migrate_milestones_stored", n))
	}
}
