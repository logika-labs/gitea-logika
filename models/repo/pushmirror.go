// Copyright 2021 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"context"
	"time"

	"gitea.dev/models/db"
	"gitea.dev/modules/log"
	"gitea.dev/modules/optional"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"xorm.io/builder"
)

// PushMirror represents mirror information of a repository.
type PushMirror struct {
	ID            int64       `xorm:"pk autoincr"`
	RepoID        int64       `xorm:"INDEX"`
	Repo          *Repository `xorm:"-"`
	RemoteName    string
	RemoteAddress string `xorm:"VARCHAR(2048)"`

	SyncOnCommit   bool `xorm:"NOT NULL DEFAULT true"`
	Interval       time.Duration
	CreatedUnix    timeutil.TimeStamp `xorm:"created"`
	LastUpdateUnix timeutil.TimeStamp `xorm:"INDEX last_update"`
	LastError      string             `xorm:"text"`
}

type PushMirrorOptions struct {
	db.ListOptions
	ID         int64
	RepoID     int64
	RemoteName string
}

func (opts PushMirrorOptions) ToOrders() string {
	return "id"
}

func (opts PushMirrorOptions) ToConds() builder.Cond {
	cond := builder.NewCond()
	if opts.RepoID > 0 {
		cond = cond.And(builder.Eq{"repo_id": opts.RepoID})
	}
	if opts.RemoteName != "" {
		cond = cond.And(builder.Eq{"remote_name": opts.RemoteName})
	}
	if opts.ID > 0 {
		cond = cond.And(builder.Eq{"id": opts.ID})
	}
	return cond
}

func init() {
	db.RegisterModel(new(PushMirror))
}

// GetRepository returns the path of the repository.
func (m *PushMirror) GetRepository(ctx context.Context) *Repository {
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
func (m *PushMirror) GetRemoteName() string {
	return m.RemoteName
}

// UpdatePushMirror updates the push-mirror
func UpdatePushMirror(ctx context.Context, m *PushMirror) error {
	_, err := db.GetEngine(ctx).ID(m.ID).AllCols().Update(m)
	return err
}

// UpdatePushMirrorInterval updates the push-mirror
func UpdatePushMirrorInterval(ctx context.Context, m *PushMirror) (err error) {
	ctx, span := tracer.Start(ctx, "push_mirror_interval_update", trace.WithAttributes(
		attribute.Int64("push_mirror_id", m.ID),
		attribute.Int64("repo_id", m.RepoID),
		attribute.Int64("mirror_interval_seconds_requested", int64(m.Interval.Seconds())),
	))
	outcome := "failed"
	defer func() {
		if err == nil {
			span.SetAttributes(
				attribute.Int64("push_mirror_rows_for_id_after", countSQL(ctx, "SELECT COUNT(*) FROM `push_mirror` WHERE id = ? AND repo_id = ?", m.ID, m.RepoID)),
				attribute.Int64("mirror_interval_seconds_after", countSQL(ctx, "SELECT `interval` FROM `push_mirror` WHERE id = ?", m.ID)/int64(time.Second)),
			)
		}
		endSpan(span, outcome, err)
	}()
	if _, err = db.GetEngine(ctx).ID(m.ID).Cols("interval").Update(m); err != nil {
		return err
	}
	outcome = "done"
	return nil
}

func DeletePushMirrors(ctx context.Context, opts PushMirrorOptions) (err error) {
	ctx, span := tracer.Start(ctx, "push_mirror_delete", trace.WithAttributes(
		attribute.Int64("repo_id", opts.RepoID),
		attribute.Int64("push_mirror_id", opts.ID),
		attribute.Bool("push_mirror_remote_name_given", opts.RemoteName != ""),
		attribute.Int64("push_mirror_repo_rows_before", countSQL(ctx, "SELECT COUNT(*) FROM `push_mirror` WHERE repo_id = ?", opts.RepoID)),
		attribute.Int64("push_mirror_rows_total_before", countSQL(ctx, "SELECT COUNT(*) FROM `push_mirror`")),
	))
	if opts.ID > 0 {
		span.SetAttributes(attribute.Int64("push_mirror_id_rows_before", countSQL(ctx, "SELECT COUNT(*) FROM `push_mirror` WHERE id = ? AND repo_id = ?", opts.ID, opts.RepoID)))
	}
	if opts.RemoteName != "" {
		span.SetAttributes(attribute.Int64("push_mirror_name_rows_before", countSQL(ctx, "SELECT COUNT(*) FROM `push_mirror` WHERE remote_name = ? AND repo_id = ?", opts.RemoteName, opts.RepoID)))
	}
	outcome := "failed"
	defer func() {
		if err == nil {
			span.SetAttributes(
				attribute.Int64("push_mirror_repo_rows_after", countSQL(ctx, "SELECT COUNT(*) FROM `push_mirror` WHERE repo_id = ?", opts.RepoID)),
				attribute.Int64("push_mirror_rows_total_after", countSQL(ctx, "SELECT COUNT(*) FROM `push_mirror`")),
			)
		}
		endSpan(span, outcome, err)
	}()
	if opts.RepoID > 0 {
		if _, err = db.Delete[PushMirror](ctx, opts); err != nil {
			return err
		}
		outcome = "done"
		return nil
	}
	return util.NewInvalidArgumentErrorf("repoID required and must be set")
}

type findPushMirrorOptions struct {
	db.ListOptions
	RepoID       int64
	SyncOnCommit optional.Option[bool]
}

func (opts findPushMirrorOptions) ToOrders() string {
	return "id"
}

func (opts findPushMirrorOptions) ToConds() builder.Cond {
	cond := builder.NewCond()
	if opts.RepoID > 0 {
		cond = cond.And(builder.Eq{"repo_id": opts.RepoID})
	}
	if opts.SyncOnCommit.Has() {
		cond = cond.And(builder.Eq{"sync_on_commit": opts.SyncOnCommit.Value()})
	}
	return cond
}

// GetPushMirrorsByRepoID returns push-mirror information of a repository.
func GetPushMirrorsByRepoID(ctx context.Context, repoID int64, listOptions db.ListOptions) ([]*PushMirror, int64, error) {
	return db.FindAndCount[PushMirror](ctx, findPushMirrorOptions{
		ListOptions: listOptions,
		RepoID:      repoID,
	})
}

func GetPushMirrorByIDAndRepoID(ctx context.Context, id, repoID int64) (*PushMirror, bool, error) {
	var pushMirror PushMirror
	has, err := db.GetEngine(ctx).Where("id = ?", id).And("repo_id = ?", repoID).Get(&pushMirror)
	if !has || err != nil {
		return nil, has, err
	}
	return &pushMirror, true, nil
}

// GetPushMirrorsSyncedOnCommit returns push-mirrors for this repo that should be updated by new commits
func GetPushMirrorsSyncedOnCommit(ctx context.Context, repoID int64) ([]*PushMirror, error) {
	return db.Find[PushMirror](ctx, findPushMirrorOptions{
		RepoID:       repoID,
		SyncOnCommit: optional.Some(true),
	})
}

// PushMirrorsIterate iterates all push-mirror repositories.
func PushMirrorsIterate(ctx context.Context, limit int, f func(idx int, bean any) error) (err error) {
	due := countSQL(ctx, "SELECT COUNT(*) FROM `push_mirror` INNER JOIN `repository` ON `repository`.id = `push_mirror`.repo_id WHERE `push_mirror`.`interval` <> 0 AND `repository`.is_archived = ? AND `push_mirror`.last_update + (`push_mirror`.`interval` / ?) <= ?",
		false, time.Second, time.Now().Unix())
	ctx, span := startMirrorDueScan(ctx, "push", limit, due)
	iterated := 0
	defer func() { endMirrorDueScan(span, iterated, err) }()
	sess := db.GetEngine(ctx).
		Table("push_mirror").
		Join("INNER", "`repository`", "`repository`.id = `push_mirror`.repo_id").
		Where("`push_mirror`.last_update + (`push_mirror`.`interval` / ?) <= ?", time.Second, time.Now().Unix()).
		And("`push_mirror`.`interval` != 0").
		And("`repository`.is_archived = ?", false).
		OrderBy("last_update ASC")
	if limit > 0 {
		sess = sess.Limit(limit)
	}
	return sess.Iterate(new(PushMirror), func(idx int, bean any) error {
		iterated++
		return f(idx, bean)
	})
}
