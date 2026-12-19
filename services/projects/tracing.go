// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package project

import (
	"context"
	"fmt"
	"hash/fnv"

	"gitea.dev/models/db"
	project_model "gitea.dev/models/project"
	user_model "gitea.dev/models/user"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/services/projects")

func failSpan(span trace.Span, err error) {
	span.RecordError(err)
	span.SetStatus(codes.Error, err.Error())
}

// digest stands for a user-written text so that before, requested and after can be compared without logging it
func digest(s string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return fmt.Sprintf("%016x", h.Sum64())
}

// issueColumnInProject reads the column the issue is placed in within the project: 0 for the default column, -1 when not in it
func issueColumnInProject(ctx context.Context, issueID, projectID int64) int64 {
	var rows []int64
	if err := db.GetEngine(ctx).Table("project_issue").Where("issue_id = ? AND project_id = ?", issueID, projectID).Cols("project_board_id").Find(&rows); err != nil {
		failSpan(trace.SpanFromContext(ctx), err)
		return -2
	}
	if len(rows) == 0 {
		return -1
	}
	return rows[0]
}

func countRows(ctx context.Context, table, cond string, args ...any) int64 {
	n, err := db.GetEngine(ctx).Table(table).Where(cond, args...).Count()
	if err != nil {
		failSpan(trace.SpanFromContext(ctx), err)
		return -1
	}
	return n
}

func projectStateAttrs(p *project_model.Project, suffix string) []attribute.KeyValue {
	return []attribute.KeyValue{
		attribute.String("project_title_digest_"+suffix, digest(p.Title)),
		attribute.String("project_description_digest_"+suffix, digest(p.Description)),
		attribute.Int("project_card_type_"+suffix, int(p.CardType)),
		attribute.Bool("project_closed_"+suffix, p.IsClosed),
	}
}

// setColumnMoveAfterAttrs counts, apart from the move's own writes, the requested issues stored at their requested place
// and the rows of those issues in other projects that point at this column
func setColumnMoveAfterAttrs(ctx context.Context, span trace.Span, column *project_model.Column, sortedIssueIDs map[int64]int64) {
	issueIDs := make([]int64, 0, len(sortedIssueIDs))
	for _, id := range sortedIssueIDs {
		issueIDs = append(issueIDs, id)
	}
	var rows []project_model.ProjectIssue
	if err := db.GetEngine(ctx).In("issue_id", issueIDs).Find(&rows); err != nil {
		failSpan(span, err)
		return
	}
	want := make(map[int64]int64, len(sortedIssueIDs))
	for sorting, id := range sortedIssueIDs {
		want[id] = sorting
	}
	var asRequested, otherProject int
	for _, r := range rows {
		if r.ProjectID != column.ProjectID {
			if r.ProjectColumnID == column.ID {
				otherProject++
			}
			continue
		}
		if r.ProjectColumnID == column.ID && r.Sorting == want[r.IssueID] {
			asRequested++
		}
	}
	span.SetAttributes(
		attribute.Int("issues_placed_as_requested_after", asRequested),
		attribute.Int("issues_other_project_in_column_after", otherProject),
	)
}

func doerID(doer *user_model.User) int64 {
	if doer == nil {
		return 0
	}
	return doer.ID
}
