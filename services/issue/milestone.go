// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package issue

import (
	"context"
	"errors"
	"fmt"

	"gitea.dev/models/db"
	issues_model "gitea.dev/models/issues"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/logika"
	notify_service "gitea.dev/services/notify"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

func changeMilestoneAssign(ctx context.Context, doer *user_model.User, issue *issues_model.Issue, oldMilestoneID int64) (err error) {
	ctx, span := logika.Tracer.Start(ctx, "issue_milestone_change", trace.WithAttributes(
		attribute.Int64("issue_id", issue.ID),
		attribute.Int64("repo_id", issue.RepoID),
		attribute.Int64("user_id", doer.ID),
		attribute.Int64("issue_milestone_id_before", oldMilestoneID),
		attribute.Int64("issue_milestone_id_requested", issue.MilestoneID),
	))
	outcome := "error"
	defer func() {
		if outcome == "changed" {
			stored := &issues_model.Issue{}
			if has, getErr := db.GetEngine(ctx).ID(issue.ID).Cols("milestone_id").Get(stored); getErr == nil && has {
				span.SetAttributes(attribute.Int64("issue_milestone_id_stored", stored.MilestoneID))
			}
		}
		span.SetAttributes(attribute.String("outcome", outcome))
		if outcome == "error" {
			logika.Fail(span, err)
		}
		span.End()
	}()

	// Only check if milestone exists if we don't remove it.
	if issue.MilestoneID > 0 {
		has, err := issues_model.HasMilestoneByRepoID(ctx, issue.RepoID, issue.MilestoneID)
		if err != nil {
			return fmt.Errorf("HasMilestoneByRepoID: %w", err)
		}
		span.SetAttributes(attribute.Bool("issue_milestone_exists_in_repo", has))
		if !has {
			outcome = "refused_milestone_not_in_repo"
			return errors.New("HasMilestoneByRepoID: issue doesn't exist")
		}
	}

	if err := issues_model.UpdateIssueCols(ctx, issue, "milestone_id"); err != nil {
		return err
	}

	if oldMilestoneID > 0 {
		if err := issues_model.UpdateMilestoneCounters(ctx, oldMilestoneID); err != nil {
			return err
		}
	}

	if issue.MilestoneID > 0 {
		if err := issues_model.UpdateMilestoneCounters(ctx, issue.MilestoneID); err != nil {
			return err
		}
	}

	if oldMilestoneID > 0 || issue.MilestoneID > 0 {
		if err := issue.LoadRepo(ctx); err != nil {
			return err
		}

		opts := &issues_model.CreateCommentOptions{
			Type:           issues_model.CommentTypeMilestone,
			Doer:           doer,
			Repo:           issue.Repo,
			Issue:          issue,
			OldMilestoneID: oldMilestoneID,
			MilestoneID:    issue.MilestoneID,
		}
		if _, err := issues_model.CreateComment(ctx, opts); err != nil {
			return err
		}
	}

	if issue.MilestoneID == 0 {
		issue.Milestone = nil
	}

	outcome = "changed"
	return nil
}

// ChangeMilestoneAssign changes assignment of milestone for issue.
func ChangeMilestoneAssign(ctx context.Context, issue *issues_model.Issue, doer *user_model.User, oldMilestoneID int64) (err error) {
	if err := db.WithTx(ctx, func(dbCtx context.Context) error {
		return changeMilestoneAssign(dbCtx, doer, issue, oldMilestoneID)
	}); err != nil {
		return err
	}

	notify_service.IssueChangeMilestone(ctx, doer, issue, oldMilestoneID)
	return nil
}
