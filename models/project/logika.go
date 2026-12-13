// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package project

import (
	"context"

	"gitea.dev/models/db"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/modules/logika"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// endSpan closes a span of a unit of work: outcome "error" marks the span failed with err, any other outcome is an
// answer the code gave on purpose.
func endSpan(span trace.Span, outcome string, err error) {
	span.SetAttributes(attribute.String("outcome", outcome))
	if outcome == "error" {
		logika.Fail(span, err)
	}
	span.End()
}

// recordProjectRemains sets what a deleted project left behind (rows that point at it) and its repository's project
// counter beside the number of projects the repository has.
func recordProjectRemains(ctx context.Context, span trace.Span, p *Project) {
	e := db.GetEngine(ctx)
	if n, err := e.Where("project_id = ?", p.ID).Count(new(ProjectIssue)); err == nil {
		span.SetAttributes(attribute.Int64("project_issues_remaining", n))
	}
	if n, err := e.Where("project_id = ?", p.ID).Count(new(Column)); err == nil {
		span.SetAttributes(attribute.Int64("project_columns_remaining", n))
	}
	if p.RepoID == 0 {
		return
	}
	repo := &repo_model.Repository{}
	if has, err := e.ID(p.RepoID).Cols("num_projects").Get(repo); err == nil && has {
		span.SetAttributes(attribute.Int64("repo_project_counter", int64(repo.NumProjects)))
	}
	if n, err := e.Where("repo_id = ? AND `type` = ?", p.RepoID, TypeRepository).Count(new(Project)); err == nil {
		span.SetAttributes(attribute.Int64("repo_project_rows", n))
	}
}
