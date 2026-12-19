// Copyright 2016 The Gogs Authors. All rights reserved.
// Copyright 2018 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"context"
	"time"

	"gitea.dev/models/db"
	"gitea.dev/modules/log"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"xorm.io/builder"
)

// ErrMirrorNotExist mirror does not exist error
var ErrMirrorNotExist = util.NewNotExistErrorf("Mirror does not exist")

// Mirror represents mirror information of a repository.
type Mirror struct {
	ID          int64       `xorm:"pk autoincr"`
	RepoID      int64       `xorm:"INDEX"`
	Repo        *Repository `xorm:"-"`
	Interval    time.Duration
	EnablePrune bool `xorm:"NOT NULL DEFAULT true"`

	UpdatedUnix    timeutil.TimeStamp `xorm:"INDEX"`
	NextUpdateUnix timeutil.TimeStamp `xorm:"INDEX"`
	LastSyncUnix   timeutil.TimeStamp `xorm:"INDEX"`

	LFS         bool   `xorm:"lfs_enabled NOT NULL DEFAULT false"`
	LFSEndpoint string `xorm:"lfs_endpoint TEXT"`

	RemoteAddress string `xorm:"VARCHAR(2048)"`
}

func init() {
	db.RegisterModel(new(Mirror))
}

// BeforeInsert will be invoked by XORM before inserting a record
func (m *Mirror) BeforeInsert() {
	if m != nil {
		m.UpdatedUnix = timeutil.TimeStampNow()
		m.NextUpdateUnix = timeutil.TimeStampNow()
	}
}

// GetRepository returns the repository.
func (m *Mirror) GetRepository(ctx context.Context) *Repository {
	if m.Repo != nil {
		return m.Repo
	}
	var err error
	m.Repo, err = GetRepositoryByID(ctx, m.RepoID)
	if err != nil {
		log.Error("getRepositoryByID[%d]: %v", m.ID, err)
	}
	return m.Repo
}

// GetRemoteName returns the name of the remote.
func (m *Mirror) GetRemoteName() string {
	return "origin"
}

// ScheduleNextUpdate calculates and sets next update time.
func (m *Mirror) ScheduleNextUpdate() {
	if m.Interval != 0 {
		m.NextUpdateUnix = timeutil.TimeStampNow().AddDuration(m.Interval)
	} else {
		m.NextUpdateUnix = 0
	}
}

// GetMirrorByRepoID returns mirror information of a repository.
func GetMirrorByRepoID(ctx context.Context, repoID int64) (*Mirror, error) {
	m, has, err := db.Get[Mirror](ctx, builder.Eq{"repo_id": repoID})
	if err != nil {
		return nil, err
	} else if !has {
		return nil, ErrMirrorNotExist
	}
	return m, nil
}

// UpdateMirror updates the mirror
func UpdateMirror(ctx context.Context, m *Mirror) error {
	return updateMirrorRow(ctx, m, false, func(ctx context.Context) error {
		_, err := db.GetEngine(ctx).ID(m.ID).AllCols().Update(m)
		return err
	})
}

// TouchMirror updates the mirror updatedUnix
func TouchMirror(ctx context.Context, m *Mirror) error {
	m.UpdatedUnix = timeutil.TimeStampNow()
	return updateMirrorRow(ctx, m, true, func(ctx context.Context) error {
		_, err := db.GetEngine(ctx).ID(m.ID).Cols("updated_unix").Update(m)
		return err
	})
}

func updateMirrorRow(ctx context.Context, m *Mirror, touchOnly bool, update func(context.Context) error) (err error) {
	ctx, span := tracer.Start(ctx, "mirror_record_update", trace.WithAttributes(
		attribute.Int64("repo_id", m.RepoID),
		attribute.Int64("mirror_id", m.ID),
		attribute.Bool("mirror_touch_only", touchOnly),
		attribute.Int64("mirror_updated_unix_requested", int64(m.UpdatedUnix)),
	))
	if !touchOnly {
		span.SetAttributes(
			attribute.Int64("mirror_interval_seconds_requested", int64(m.Interval.Seconds())),
			attribute.Int64("mirror_next_update_unix_requested", int64(m.NextUpdateUnix)),
			attribute.Bool("mirror_prune_requested", m.EnablePrune),
			attribute.Bool("mirror_lfs_requested", m.LFS),
		)
	}
	outcome := "failed"
	defer func() {
		if err == nil {
			span.SetAttributes(
				attribute.Int64("mirror_rows_for_id_after", countSQL(ctx, "SELECT COUNT(*) FROM `mirror` WHERE id = ?", m.ID)),
				attribute.Int64("mirror_repo_id_after", countSQL(ctx, "SELECT repo_id FROM `mirror` WHERE id = ?", m.ID)),
				attribute.Int64("mirror_updated_unix_after", countSQL(ctx, "SELECT updated_unix FROM `mirror` WHERE id = ?", m.ID)),
				attribute.Int64("mirror_interval_seconds_after", countSQL(ctx, "SELECT `interval` FROM `mirror` WHERE id = ?", m.ID)/int64(time.Second)),
				attribute.Int64("mirror_next_update_unix_after", countSQL(ctx, "SELECT next_update_unix FROM `mirror` WHERE id = ?", m.ID)),
				attribute.Bool("mirror_prune_after", countSQL(ctx, "SELECT COUNT(*) FROM `mirror` WHERE id = ? AND enable_prune = ?", m.ID, true) == 1),
				attribute.Bool("mirror_lfs_after", countSQL(ctx, "SELECT COUNT(*) FROM `mirror` WHERE id = ? AND lfs_enabled = ?", m.ID, true) == 1),
			)
		}
		endSpan(span, outcome, err)
	}()
	if err = update(ctx); err != nil {
		return err
	}
	outcome = "done"
	return nil
}

// DeleteMirrorByRepoID deletes a mirror by repoID
func DeleteMirrorByRepoID(ctx context.Context, repoID int64) (err error) {
	ctx, span := tracer.Start(ctx, "mirror_record_delete", trace.WithAttributes(
		attribute.Int64("repo_id", repoID),
		attribute.Int64("mirror_repo_rows_before", countSQL(ctx, "SELECT COUNT(*) FROM `mirror` WHERE repo_id = ?", repoID)),
		attribute.Int64("mirror_rows_total_before", countSQL(ctx, "SELECT COUNT(*) FROM `mirror`")),
	))
	outcome := "failed"
	defer func() {
		if err == nil {
			span.SetAttributes(
				attribute.Int64("mirror_repo_rows_after", countSQL(ctx, "SELECT COUNT(*) FROM `mirror` WHERE repo_id = ?", repoID)),
				attribute.Int64("mirror_rows_total_after", countSQL(ctx, "SELECT COUNT(*) FROM `mirror`")),
			)
		}
		endSpan(span, outcome, err)
	}()
	if _, err = db.GetEngine(ctx).Delete(&Mirror{RepoID: repoID}); err != nil {
		return err
	}
	outcome = "done"
	return nil
}

// MirrorsIterate iterates all mirror repositories.
func MirrorsIterate(ctx context.Context, limit int, f func(idx int, bean any) error) (err error) {
	now := time.Now().Unix()
	ctx, span := startMirrorDueScan(ctx, "pull", limit, countSQL(ctx, "SELECT COUNT(*) FROM `mirror` WHERE next_update_unix <= ? AND next_update_unix <> 0", now))
	iterated := 0
	defer func() { endMirrorDueScan(span, iterated, err) }()
	sess := db.GetEngine(ctx).
		Where("next_update_unix<=?", time.Now().Unix()).
		And("next_update_unix!=0").
		OrderBy("updated_unix ASC")
	if limit > 0 {
		sess = sess.Limit(limit)
	}
	return sess.Iterate(new(Mirror), func(idx int, bean any) error {
		iterated++
		return f(idx, bean)
	})
}

func startMirrorDueScan(ctx context.Context, kind string, limit int, due int64) (context.Context, trace.Span) {
	return tracer.Start(ctx, "mirror_due_scan", trace.WithAttributes(
		attribute.String("mirror_kind", kind),
		attribute.Int("mirror_scan_limit", limit),
		attribute.Int64("mirrors_due_before", due),
	))
}

func endMirrorDueScan(span trace.Span, iterated int, err error) {
	span.SetAttributes(attribute.Int("mirrors_iterated", iterated))
	endSpan(span, "done", err)
}

// InsertMirror inserts a mirror to database
func InsertMirror(ctx context.Context, mirror *Mirror) (err error) {
	ctx, span := tracer.Start(ctx, "mirror_record_create", trace.WithAttributes(
		attribute.Int64("repo_id", mirror.RepoID),
		attribute.Int64("mirror_interval_seconds_requested", int64(mirror.Interval.Seconds())),
		attribute.Int64("mirror_repo_rows_before", countSQL(ctx, "SELECT COUNT(*) FROM `mirror` WHERE repo_id = ?", mirror.RepoID)),
	))
	outcome := "failed"
	defer func() {
		if err == nil {
			span.SetAttributes(
				attribute.Int64("mirror_repo_rows_after", countSQL(ctx, "SELECT COUNT(*) FROM `mirror` WHERE repo_id = ?", mirror.RepoID)),
				attribute.Int64("mirror_interval_seconds_after", countSQL(ctx, "SELECT `interval` FROM `mirror` WHERE id = ?", mirror.ID)/int64(time.Second)),
				attribute.Int64("mirror_next_update_unix_after", countSQL(ctx, "SELECT next_update_unix FROM `mirror` WHERE id = ?", mirror.ID)),
			)
		}
		endSpan(span, outcome, err)
	}()
	if _, err = db.GetEngine(ctx).Insert(mirror); err != nil {
		return err
	}
	outcome = "done"
	return nil
}
