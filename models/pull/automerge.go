// Copyright 2022 Gitea. All rights reserved.
// SPDX-License-Identifier: MIT

package pull

import (
	"context"
	"fmt"

	"gitea.dev/models/db"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/logika"
	"gitea.dev/modules/timeutil"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// AutoMerge represents a pull request scheduled for merging when checks succeed
type AutoMerge struct {
	ID                     int64                 `xorm:"pk autoincr"`
	PullID                 int64                 `xorm:"UNIQUE"`
	DoerID                 int64                 `xorm:"INDEX NOT NULL"`
	Doer                   *user_model.User      `xorm:"-"`
	MergeStyle             repo_model.MergeStyle `xorm:"varchar(30)"`
	Message                string                `xorm:"LONGTEXT"`
	DeleteBranchAfterMerge bool
	CreatedUnix            timeutil.TimeStamp `xorm:"created"`
	MergedCommitID         string             `xorm:"VARCHAR(64)"`
}

// TableName return database table name for xorm
func (AutoMerge) TableName() string {
	return "pull_auto_merge"
}

func init() {
	db.RegisterModel(new(AutoMerge))
}

// ErrAlreadyScheduledToAutoMerge represents a "PullRequestHasMerged"-error
type ErrAlreadyScheduledToAutoMerge struct {
	PullID int64
}

func (err ErrAlreadyScheduledToAutoMerge) Error() string {
	return fmt.Sprintf("pull request is already scheduled to auto merge when checks succeed [pull_id: %d]", err.PullID)
}

// IsErrAlreadyScheduledToAutoMerge checks if an error is a ErrAlreadyScheduledToAutoMerge.
func IsErrAlreadyScheduledToAutoMerge(err error) bool {
	_, ok := err.(ErrAlreadyScheduledToAutoMerge)
	return ok
}

// ScheduleAutoMerge schedules a pull request to be merged when all checks succeed
func ScheduleAutoMerge(ctx context.Context, doer *user_model.User, pullID int64, style repo_model.MergeStyle, message string, deleteBranchAfterMerge bool) (err error) {
	ctx, span := logika.Tracer.Start(ctx, "pull_automerge_schedule", trace.WithAttributes(
		attribute.Int64("pull_request_id", pullID),
		attribute.Int64("user_id", doer.ID),
		attribute.String("merge_style", string(style)),
	))
	outcome := "error"
	defer func() {
		if outcome == "scheduled" {
			if n, countErr := db.GetEngine(ctx).Where("pull_id = ?", pullID).Count(new(AutoMerge)); countErr == nil {
				span.SetAttributes(attribute.Int64("automerge_rows_after", n))
			}
		}
		span.SetAttributes(attribute.String("outcome", outcome))
		if outcome == "error" {
			logika.Fail(span, err)
		}
		span.End()
	}()

	// Check if we already have a merge scheduled for that pull request
	exists, _, err := GetScheduledMergeByPullID(ctx, pullID)
	if err != nil {
		return err
	}
	span.SetAttributes(attribute.Bool("automerge_already_scheduled", exists))
	if exists {
		outcome = "refused_already_scheduled"
		return ErrAlreadyScheduledToAutoMerge{PullID: pullID}
	}

	_, err = db.GetEngine(ctx).Insert(&AutoMerge{
		DoerID:                 doer.ID,
		PullID:                 pullID,
		MergeStyle:             style,
		Message:                message,
		DeleteBranchAfterMerge: deleteBranchAfterMerge,
	})
	if err == nil {
		outcome = "scheduled"
	}
	return err
}

// GetScheduledMergeByPullID gets a scheduled pull request merge by pull request id
func GetScheduledMergeByPullID(ctx context.Context, pullID int64) (bool, *AutoMerge, error) {
	scheduledPRM := &AutoMerge{}
	exists, err := db.GetEngine(ctx).Where("pull_id = ?", pullID).Get(scheduledPRM)
	if err != nil || !exists {
		return false, nil, err
	}

	scheduledPRM.DoerID, scheduledPRM.Doer, err = user_model.GetPossibleUserByID(ctx, scheduledPRM.DoerID)
	return true, scheduledPRM, err
}

func GetScheduledMergePullIDsSince(ctx context.Context, since timeutil.TimeStamp) ([]int64, error) {
	var pullIDs []int64
	err := db.GetEngine(ctx).Table(&AutoMerge{}).Where("created_unix >= ?", since).Cols("pull_id").Find(&pullIDs)
	return pullIDs, err
}

func DeleteScheduledAutoMerge(ctx context.Context, pullID int64) (int64, error) {
	return db.GetEngine(ctx).Where("pull_id = ?", pullID).Delete(&AutoMerge{})
}
