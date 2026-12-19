// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package migrations

import (
	"context"

	base "gitea.dev/modules/migration"
	"gitea.dev/modules/structs"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// tracingDownloader logs each listing call to the source service as a migrate_fetch span;
// the per-issue comment and review calls are not, their errors fail migrate_transfer
type tracingDownloader struct {
	base.Downloader
	service structs.GitServiceType
}

func (d *tracingDownloader) start(ctx context.Context, kind string, attrs ...attribute.KeyValue) (context.Context, trace.Span) {
	attrs = append(attrs, attribute.String("migrate_service", d.service.Name()), attribute.String("migrate_fetch_kind", kind))
	return tracer.Start(ctx, "migrate_fetch", trace.WithAttributes(attrs...))
}

func endFetch(span trace.Span, items int, err error) {
	outcome := "fetched"
	switch {
	case base.IsErrNotSupported(err):
		outcome = "unsupported"
	case err != nil:
		outcome = "failed"
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.SetAttributes(attribute.String("outcome", outcome), attribute.Int64("migrate_items", int64(items)))
	span.End()
}

func pageAttrs(page, perPage int) []attribute.KeyValue {
	return []attribute.KeyValue{attribute.Int64("migrate_page", int64(page)), attribute.Int64("migrate_per_page", int64(perPage))}
}

func (d *tracingDownloader) GetRepoInfo(ctx context.Context) (*base.Repository, error) {
	ctx, span := d.start(ctx, "repo_info")
	repo, err := d.Downloader.GetRepoInfo(ctx)
	endFetch(span, util1(repo != nil), err)
	return repo, err
}

func (d *tracingDownloader) GetTopics(ctx context.Context) ([]string, error) {
	ctx, span := d.start(ctx, "topics")
	topics, err := d.Downloader.GetTopics(ctx)
	endFetch(span, len(topics), err)
	return topics, err
}

func (d *tracingDownloader) GetMilestones(ctx context.Context) ([]*base.Milestone, error) {
	ctx, span := d.start(ctx, "milestones")
	milestones, err := d.Downloader.GetMilestones(ctx)
	endFetch(span, len(milestones), err)
	return milestones, err
}

func (d *tracingDownloader) GetReleases(ctx context.Context) ([]*base.Release, error) {
	ctx, span := d.start(ctx, "releases")
	releases, err := d.Downloader.GetReleases(ctx)
	endFetch(span, len(releases), err)
	return releases, err
}

func (d *tracingDownloader) GetLabels(ctx context.Context) ([]*base.Label, error) {
	ctx, span := d.start(ctx, "labels")
	labels, err := d.Downloader.GetLabels(ctx)
	endFetch(span, len(labels), err)
	return labels, err
}

func (d *tracingDownloader) GetIssues(ctx context.Context, page, perPage int) ([]*base.Issue, bool, error) {
	ctx, span := d.start(ctx, "issues", pageAttrs(page, perPage)...)
	issues, isEnd, err := d.Downloader.GetIssues(ctx, page, perPage)
	span.SetAttributes(attribute.Bool("migrate_page_is_end", isEnd))
	endFetch(span, len(issues), err)
	return issues, isEnd, err
}

func (d *tracingDownloader) GetAllComments(ctx context.Context, page, perPage int) ([]*base.Comment, bool, error) {
	ctx, span := d.start(ctx, "comments", pageAttrs(page, perPage)...)
	comments, isEnd, err := d.Downloader.GetAllComments(ctx, page, perPage)
	span.SetAttributes(attribute.Bool("migrate_page_is_end", isEnd))
	endFetch(span, len(comments), err)
	return comments, isEnd, err
}

func (d *tracingDownloader) GetPullRequests(ctx context.Context, page, perPage int) ([]*base.PullRequest, bool, error) {
	ctx, span := d.start(ctx, "pulls", pageAttrs(page, perPage)...)
	prs, isEnd, err := d.Downloader.GetPullRequests(ctx, page, perPage)
	span.SetAttributes(attribute.Bool("migrate_page_is_end", isEnd))
	endFetch(span, len(prs), err)
	return prs, isEnd, err
}

func util1(b bool) int {
	if b {
		return 1
	}
	return 0
}
