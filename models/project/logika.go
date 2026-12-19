// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package project

import (
	"context"
	"strings"

	"gitea.dev/models/db"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/models/project")

// endSpan closes a unit of work: a refusal of the caller's request (outcome refused_*) ends clean, any other error fails it.
func endSpan(span trace.Span, err error, outcome string) {
	if err != nil && !strings.HasPrefix(outcome, "refused_") {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		outcome = "failed"
	}
	span.SetAttributes(attribute.String("outcome", outcome))
	span.End()
}

func countRows(ctx context.Context, table, cond string, args ...any) (int64, error) {
	return db.GetEngine(ctx).Table(table).Where(cond, args...).Count()
}

// setRepoProjectNums logs the repository's stored project counters before or after a write; owner projects have none.
func setRepoProjectNums(ctx context.Context, span trace.Span, repoID int64, after bool) error {
	if repoID == 0 {
		return nil
	}
	var nums struct {
		NumProjects       int64
		NumClosedProjects int64
	}
	if _, err := db.GetEngine(ctx).Table("repository").Where("id = ?", repoID).Cols("num_projects", "num_closed_projects").Get(&nums.NumProjects, &nums.NumClosedProjects); err != nil {
		return err
	}
	if after {
		span.SetAttributes(attribute.Int64("repo_num_projects_after", nums.NumProjects), attribute.Int64("repo_num_closed_projects_after", nums.NumClosedProjects))
	} else {
		span.SetAttributes(attribute.Int64("repo_num_projects_before", nums.NumProjects), attribute.Int64("repo_num_closed_projects_before", nums.NumClosedProjects))
	}
	return nil
}

// setProjectColumns logs, by queries of its own, a project's columns and default columns before or after a change.
func setProjectColumns(ctx context.Context, span trace.Span, projectID int64, after bool) error {
	columns, err := countRows(ctx, "project_board", "project_id = ?", projectID)
	if err != nil {
		return err
	}
	defaults, err := countRows(ctx, "project_board", "project_id = ? AND `default` = ?", projectID, true)
	if err != nil {
		return err
	}
	if after {
		span.SetAttributes(attribute.Int64("project_columns_after", columns), attribute.Int64("project_default_columns_after", defaults))
	} else {
		span.SetAttributes(attribute.Int64("project_columns_before", columns), attribute.Int64("project_default_columns_before", defaults))
	}
	return nil
}

// setProjectLeftovers logs, by queries of its own, what remains of the deleted projects and their rows.
func setProjectLeftovers(ctx context.Context, span trace.Span, projectIDs []int64) error {
	e := db.GetEngine(ctx)
	projectsLeft, err := e.Table("project").In("id", projectIDs).Count()
	if err != nil {
		return err
	}
	issuesLeft, err := e.Table("project_issue").In("project_id", projectIDs).Count()
	if err != nil {
		return err
	}
	columnsLeft, err := e.Table("project_board").In("project_id", projectIDs).Count()
	if err != nil {
		return err
	}
	span.SetAttributes(
		attribute.Int64("projects_deleted_requested", int64(len(projectIDs))),
		attribute.Int64("projects_left", projectsLeft),
		attribute.Int64("project_issue_links_left", issuesLeft),
		attribute.Int64("project_columns_left", columnsLeft),
	)
	return nil
}
