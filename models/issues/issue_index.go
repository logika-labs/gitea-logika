// Copyright 2017 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package issues

import (
	"context"

	"gitea.dev/models/db"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// RecalculateIssueIndexForRepo create issue_index for repo if not exist and
// update it based on highest index of existing issues assigned to a repo
func RecalculateIssueIndexForRepo(ctx context.Context, repoID int64) (err error) {
	ctx, span := tracer.Start(ctx, "issue_index_recalculate", trace.WithAttributes(attribute.Int64("repo_id", repoID)))
	outcome := "done"
	defer func() { endSpan(span, err, outcome) }()

	return db.WithTx(ctx, func(ctx context.Context) error {
		var maxIndex int64
		if _, err := db.GetEngine(ctx).Select(" MAX(`index`)").Table("issue").Where("repo_id=?", repoID).Get(&maxIndex); err != nil {
			return err
		}

		if err := db.SyncMaxResourceIndex(ctx, "issue_index", repoID, maxIndex); err != nil {
			return err
		}
		var issues, highest, stored int64
		if _, err := db.GetEngine(ctx).SQL("SELECT count(*), coalesce(max(`index`), 0) FROM issue WHERE repo_id = ?", repoID).Get(&issues, &highest); err != nil {
			return err
		}
		if _, err := db.GetEngine(ctx).SQL("SELECT max_index FROM issue_index WHERE group_id = ?", repoID).Get(&stored); err != nil {
			return err
		}
		span.SetAttributes(attribute.Int64("repo_issues_counted", issues), attribute.Int64("issue_index_highest", highest), attribute.Int64("issue_index_stored_after", stored))
		return nil
	})
}
