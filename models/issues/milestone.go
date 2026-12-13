// Copyright 2017 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package issues

import (
	"context"
	"fmt"
	"html/template"
	"strings"

	"gitea.dev/models/db"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/modules/logika"
	"gitea.dev/modules/optional"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"xorm.io/builder"
)

// ErrMilestoneNotExist represents a "MilestoneNotExist" kind of error.
type ErrMilestoneNotExist struct {
	ID     int64
	RepoID int64
	Name   string
}

// IsErrMilestoneNotExist checks if an error is a ErrMilestoneNotExist.
func IsErrMilestoneNotExist(err error) bool {
	_, ok := err.(ErrMilestoneNotExist)
	return ok
}

func (err ErrMilestoneNotExist) Error() string {
	if len(err.Name) > 0 {
		return fmt.Sprintf("milestone does not exist [name: %s, repo_id: %d]", err.Name, err.RepoID)
	}
	return fmt.Sprintf("milestone does not exist [id: %d, repo_id: %d]", err.ID, err.RepoID)
}

func (err ErrMilestoneNotExist) Unwrap() error {
	return util.ErrNotExist
}

// Milestone represents a milestone of repository.
type Milestone struct {
	ID              int64                  `xorm:"pk autoincr"`
	RepoID          int64                  `xorm:"INDEX"`
	Repo            *repo_model.Repository `xorm:"-"`
	Name            string
	Content         string        `xorm:"TEXT"`
	RenderedContent template.HTML `xorm:"-"`
	IsClosed        bool
	NumIssues       int
	NumClosedIssues int
	NumOpenIssues   int  `xorm:"-"`
	Completeness    int  // Percentage(1-100).
	IsOverdue       bool `xorm:"-"`

	CreatedUnix    timeutil.TimeStamp `xorm:"INDEX created"`
	UpdatedUnix    timeutil.TimeStamp `xorm:"INDEX updated"`
	DeadlineUnix   timeutil.TimeStamp
	ClosedDateUnix timeutil.TimeStamp
	DeadlineString string `xorm:"-"`

	TotalTrackedTime int64 `xorm:"-"`
}

func init() {
	db.RegisterModel(new(Milestone))
}

// BeforeUpdate is invoked from XORM before updating this object.
func (m *Milestone) BeforeUpdate() {
	if m.NumIssues > 0 {
		m.Completeness = m.NumClosedIssues * 100 / m.NumIssues
	} else if m.IsClosed {
		m.Completeness = 100
	} else {
		m.Completeness = 0
	}
}

// AfterLoad is invoked from XORM after setting the value of a field of
// this object.
func (m *Milestone) AfterLoad() {
	m.NumOpenIssues = m.NumIssues - m.NumClosedIssues
	if m.DeadlineUnix == 0 {
		return
	}
	m.DeadlineString = m.DeadlineUnix.FormatDate()
	if m.IsClosed {
		m.IsOverdue = m.ClosedDateUnix >= m.DeadlineUnix
	} else {
		m.IsOverdue = timeutil.TimeStampNow() >= m.DeadlineUnix
	}
}

// State returns string representation of milestone status.
func (m *Milestone) State() api.StateType {
	if m.IsClosed {
		return api.StateClosed
	}
	return api.StateOpen
}

// NewMilestone creates new milestone of repository.
func NewMilestone(ctx context.Context, m *Milestone) (err error) {
	return db.WithTx(ctx, func(ctx context.Context) error {
		m.Name = strings.TrimSpace(m.Name)

		if err = db.Insert(ctx, m); err != nil {
			return err
		}

		_, err = db.Exec(ctx, "UPDATE `repository` SET num_milestones = num_milestones + 1 WHERE id = ?", m.RepoID)
		return err
	})
}

// HasMilestoneByRepoID returns if the milestone exists in the repository.
func HasMilestoneByRepoID(ctx context.Context, repoID, id int64) (bool, error) {
	return db.GetEngine(ctx).ID(id).Where("repo_id=?", repoID).Exist(new(Milestone))
}

// GetMilestoneByRepoID returns the milestone in a repository.
func GetMilestoneByRepoID(ctx context.Context, repoID, id int64) (*Milestone, error) {
	m := new(Milestone)
	has, err := db.GetEngine(ctx).ID(id).Where("repo_id=?", repoID).Get(m)
	if err != nil {
		return nil, err
	} else if !has {
		return nil, ErrMilestoneNotExist{ID: id, RepoID: repoID}
	}
	return m, nil
}

// GetMilestoneByRepoIDANDName return a milestone if one exist by name and repo
func GetMilestoneByRepoIDANDName(ctx context.Context, repoID int64, name string) (*Milestone, error) {
	var mile Milestone
	has, err := db.GetEngine(ctx).Where("repo_id=? AND name=?", repoID, name).Get(&mile)
	if err != nil {
		return nil, err
	}
	if !has {
		return nil, ErrMilestoneNotExist{Name: name, RepoID: repoID}
	}
	return &mile, nil
}

// UpdateMilestone updates information of given milestone.
func UpdateMilestone(ctx context.Context, m *Milestone, oldIsClosed bool) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		if m.IsClosed && !oldIsClosed {
			m.ClosedDateUnix = timeutil.TimeStampNow()
		}

		if err := updateMilestone(ctx, m); err != nil {
			return err
		}

		// if IsClosed changed, update milestone numbers of repository
		if oldIsClosed != m.IsClosed {
			if err := updateRepoMilestoneNum(ctx, m.RepoID); err != nil {
				return err
			}
		}
		return nil
	})
}

func updateMilestone(ctx context.Context, m *Milestone) error {
	m.Name = strings.TrimSpace(m.Name)
	_, err := db.GetEngine(ctx).ID(m.ID).AllCols().Update(m)
	if err != nil {
		return err
	}
	return UpdateMilestoneCounters(ctx, m.ID)
}

// UpdateMilestoneCounters calculates NumIssues, NumClosesIssues and Completeness
func UpdateMilestoneCounters(ctx context.Context, id int64) (err error) {
	ctx, span := logika.Tracer.Start(ctx, "milestone_counters_update", trace.WithAttributes(attribute.Int64("milestone_id", id)))
	defer func() {
		if err == nil {
			m := &Milestone{}
			if has, getErr := db.GetEngine(ctx).ID(id).Get(m); getErr == nil && has {
				span.SetAttributes(
					attribute.Int64("repo_id", m.RepoID),
					attribute.Bool("milestone_is_closed", m.IsClosed),
					attribute.Int64("milestone_issues_stored", int64(m.NumIssues)),
					attribute.Int64("milestone_issues_closed_stored", int64(m.NumClosedIssues)),
					attribute.Int64("milestone_completeness_stored", int64(m.Completeness)),
				)
			}
			if n, countErr := db.GetEngine(ctx).Where("milestone_id = ?", id).Count(new(Issue)); countErr == nil {
				span.SetAttributes(attribute.Int64("milestone_issues_counted", n))
			}
			if n, countErr := db.GetEngine(ctx).Where("milestone_id = ? AND is_closed = ?", id, true).Count(new(Issue)); countErr == nil {
				span.SetAttributes(attribute.Int64("milestone_issues_closed_counted", n))
			}
		}
		endSpan(span, util.Iif(err == nil, "updated", "error"), err)
	}()
	e := db.GetEngine(ctx)
	_, err = e.ID(id).
		Cols("num_issues", "num_closed_issues").
		SetExpr("num_issues", builder.Select("count(*)").From("issue").Where(
			builder.Eq{"milestone_id": id},
		)).
		SetExpr("num_closed_issues", builder.Select("count(*)").From("issue").Where(
			builder.Eq{
				"milestone_id": id,
				"is_closed":    true,
			},
		)).
		Update(&Milestone{})
	if err != nil {
		return err
	}
	_, err = e.Exec("UPDATE `milestone` SET completeness=(CASE WHEN is_closed = ? AND num_issues = 0 THEN 100 ELSE 100*num_closed_issues/(CASE WHEN num_issues > 0 THEN num_issues ELSE 1 END) END) WHERE id=?",
		true, id,
	)
	return err
}

// ChangeMilestoneStatusByRepoIDAndID changes a milestone open/closed status if the milestone ID is in the repo.
func ChangeMilestoneStatusByRepoIDAndID(ctx context.Context, repoID, milestoneID int64, isClosed bool) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		m := &Milestone{
			ID:     milestoneID,
			RepoID: repoID,
		}

		has, err := db.GetEngine(ctx).ID(milestoneID).Where("repo_id = ?", repoID).Get(m)
		if err != nil {
			return err
		} else if !has {
			return ErrMilestoneNotExist{ID: milestoneID, RepoID: repoID}
		}

		return changeMilestoneStatus(ctx, m, isClosed)
	})
}

// ChangeMilestoneStatus changes the milestone open/closed status.
func ChangeMilestoneStatus(ctx context.Context, m *Milestone, isClosed bool) (err error) {
	return db.WithTx(ctx, func(ctx context.Context) error {
		return changeMilestoneStatus(ctx, m, isClosed)
	})
}

func changeMilestoneStatus(ctx context.Context, m *Milestone, isClosed bool) (err error) {
	ctx, span := logika.Tracer.Start(ctx, "milestone_status_change", trace.WithAttributes(
		attribute.Int64("milestone_id", m.ID),
		attribute.Int64("repo_id", m.RepoID),
		attribute.Bool("milestone_closed_requested", isClosed),
	))
	outcome := "error"
	defer func() {
		if err == nil {
			stored := &Milestone{}
			if has, getErr := db.GetEngine(ctx).ID(m.ID).Cols("is_closed").Get(stored); getErr == nil && has {
				span.SetAttributes(attribute.Bool("milestone_closed_stored", stored.IsClosed))
			}
			repo := &repo_model.Repository{}
			if has, getErr := db.GetEngine(ctx).ID(m.RepoID).Cols("num_milestones", "num_closed_milestones").Get(repo); getErr == nil && has {
				span.SetAttributes(attribute.Int64("repo_milestone_counter_closed", int64(repo.NumClosedMilestones)))
			}
			if n, countErr := db.GetEngine(ctx).Where("repo_id = ? AND is_closed = ?", m.RepoID, true).Count(new(Milestone)); countErr == nil {
				span.SetAttributes(attribute.Int64("repo_milestone_rows_closed", n))
			}
		}
		endSpan(span, outcome, err)
	}()

	m.IsClosed = isClosed
	if isClosed {
		m.ClosedDateUnix = timeutil.TimeStampNow()
	}

	count, err := db.GetEngine(ctx).ID(m.ID).Where("repo_id = ? AND is_closed = ?", m.RepoID, !isClosed).Cols("is_closed", "closed_date_unix").Update(m)
	if err != nil {
		return err
	}
	if count < 1 {
		outcome = "skipped_already_in_state"
		return nil
	}

	if err := UpdateMilestoneCounters(ctx, m.ID); err != nil {
		return err
	}

	if err := updateRepoMilestoneNum(ctx, m.RepoID); err != nil {
		return err
	}
	outcome = "changed"
	return nil
}

// DeleteMilestoneByRepoID deletes a milestone from a repository.
func DeleteMilestoneByRepoID(ctx context.Context, repoID, id int64) (err error) {
	ctx, span := logika.Tracer.Start(ctx, "milestone_delete", trace.WithAttributes(
		attribute.Int64("repo_id", repoID),
		attribute.Int64("milestone_id", id),
	))
	outcome := "error"
	defer func() {
		if outcome == "deleted" {
			if n, countErr := db.GetEngine(ctx).Where("milestone_id = ?", id).Count(new(Issue)); countErr == nil {
				span.SetAttributes(attribute.Int64("milestone_issues_remaining", n))
			}
			if n, countErr := db.GetEngine(ctx).ID(id).Count(new(Milestone)); countErr == nil {
				span.SetAttributes(attribute.Int64("milestone_rows_remaining", n))
			}
			repo := &repo_model.Repository{}
			if has, getErr := db.GetEngine(ctx).ID(repoID).Cols("num_milestones", "num_closed_milestones").Get(repo); getErr == nil && has {
				span.SetAttributes(attribute.Int64("repo_milestone_counter_total", int64(repo.NumMilestones)))
			}
			if n, countErr := db.GetEngine(ctx).Where("repo_id = ?", repoID).Count(new(Milestone)); countErr == nil {
				span.SetAttributes(attribute.Int64("repo_milestone_rows_total", n))
			}
		}
		endSpan(span, outcome, err)
	}()

	m, err := GetMilestoneByRepoID(ctx, repoID, id)
	if err != nil {
		if IsErrMilestoneNotExist(err) {
			outcome = "skipped_not_found"
			return nil
		}
		return err
	}

	repo, err := repo_model.GetRepositoryByID(ctx, m.RepoID)
	if err != nil {
		return err
	}

	return db.WithTx(ctx, func(ctx context.Context) error {
		if _, err = db.DeleteByID[Milestone](ctx, m.ID); err != nil {
			return err
		}

		numMilestones, err := db.Count[Milestone](ctx, FindMilestoneOptions{
			RepoID: repo.ID,
		})
		if err != nil {
			return err
		}
		numClosedMilestones, err := db.Count[Milestone](ctx, FindMilestoneOptions{
			RepoID:   repo.ID,
			IsClosed: optional.Some(true),
		})
		if err != nil {
			return err
		}
		repo.NumMilestones = int(numMilestones)
		repo.NumClosedMilestones = int(numClosedMilestones)

		if _, err = db.GetEngine(ctx).ID(repo.ID).Cols("num_milestones, num_closed_milestones").Update(repo); err != nil {
			return err
		}

		_, err = db.Exec(ctx, "UPDATE `issue` SET milestone_id = 0 WHERE milestone_id = ?", m.ID)
		if err == nil {
			outcome = "deleted"
		}
		return err
	})
}

func updateRepoMilestoneNum(ctx context.Context, repoID int64) error {
	_, err := db.GetEngine(ctx).Exec("UPDATE `repository` SET num_milestones=(SELECT count(*) FROM milestone WHERE repo_id=?),num_closed_milestones=(SELECT count(*) FROM milestone WHERE repo_id=? AND is_closed=?) WHERE id=?",
		repoID,
		repoID,
		true,
		repoID,
	)
	return err
}

// LoadTotalTrackedTime loads the tracked time for the milestone
func (m *Milestone) LoadTotalTrackedTime(ctx context.Context) error {
	type totalTimesByMilestone struct {
		MilestoneID int64
		Time        int64
	}
	totalTime := &totalTimesByMilestone{MilestoneID: m.ID}
	has, err := db.GetEngine(ctx).Table("issue").
		Join("INNER", "milestone", "issue.milestone_id = milestone.id").
		Join("LEFT", "tracked_time", "tracked_time.issue_id = issue.id").
		Where("tracked_time.deleted = ?", false).
		Select("milestone_id, sum(time) as time").
		Where("milestone_id = ?", m.ID).
		GroupBy("milestone_id").
		Get(totalTime)
	if err != nil {
		return err
	} else if !has {
		return nil
	}
	m.TotalTrackedTime = totalTime.Time
	return nil
}

// InsertMilestones creates milestones of repository.
func InsertMilestones(ctx context.Context, ms ...*Milestone) (err error) {
	if len(ms) == 0 {
		return nil
	}

	return db.WithTx(ctx, func(ctx context.Context) error {
		// to return the id, so we should not use batch insert
		for _, m := range ms {
			if _, err = db.GetEngine(ctx).NoAutoTime().Insert(m); err != nil {
				return err
			}
		}

		_, err = db.Exec(ctx, "UPDATE `repository` SET num_milestones = num_milestones + ? WHERE id = ?", len(ms), ms[0].RepoID)
		return err
	})
}
