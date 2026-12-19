// Copyright 2020 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package git

import (
	"context"
	"fmt"

	"gitea.dev/models/db"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unit"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/lfs"
	"gitea.dev/modules/log"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"xorm.io/builder"
)

// ErrLFSLockNotExist represents a "LFSLockNotExist" kind of error.
type ErrLFSLockNotExist struct {
	ID     int64
	RepoID int64
	Path   string
}

// IsErrLFSLockNotExist checks if an error is a ErrLFSLockNotExist.
func IsErrLFSLockNotExist(err error) bool {
	_, ok := err.(ErrLFSLockNotExist)
	return ok
}

func (err ErrLFSLockNotExist) Error() string {
	return fmt.Sprintf("lfs lock does not exist [id: %d, rid: %d, path: %s]", err.ID, err.RepoID, err.Path)
}

func (err ErrLFSLockNotExist) Unwrap() error {
	return util.ErrNotExist
}

// ErrLFSLockAlreadyExist represents a "LFSLockAlreadyExist" kind of error.
type ErrLFSLockAlreadyExist struct {
	RepoID int64
	Path   string
}

// IsErrLFSLockAlreadyExist checks if an error is a ErrLFSLockAlreadyExist.
func IsErrLFSLockAlreadyExist(err error) bool {
	_, ok := err.(ErrLFSLockAlreadyExist)
	return ok
}

func (err ErrLFSLockAlreadyExist) Error() string {
	return fmt.Sprintf("lfs lock already exists [rid: %d, path: %s]", err.RepoID, err.Path)
}

func (err ErrLFSLockAlreadyExist) Unwrap() error {
	return util.ErrAlreadyExist
}

// ErrLFSFileLocked represents a "LFSFileLocked" kind of error.
type ErrLFSFileLocked struct {
	RepoID   int64
	Path     string
	UserName string
}

func (err ErrLFSFileLocked) Error() string {
	return fmt.Sprintf("File is lfs locked [repo: %d, locked by: %s, path: %s]", err.RepoID, err.UserName, err.Path)
}

func (err ErrLFSFileLocked) Unwrap() error {
	return util.ErrPermissionDenied
}

// LFSMetaObject stores metadata for LFS tracked files.
type LFSMetaObject struct {
	ID           int64 `xorm:"pk autoincr"`
	lfs.Pointer  `xorm:"extends"`
	RepositoryID int64              `xorm:"UNIQUE(s) INDEX NOT NULL"`
	CreatedUnix  timeutil.TimeStamp `xorm:"created"`
	UpdatedUnix  timeutil.TimeStamp `xorm:"INDEX updated"`
}

func init() {
	db.RegisterModel(new(LFSMetaObject))
}

// LFSTokenResponse defines the JSON structure in which the JWT token is stored.
// This structure is fetched via SSH and passed by the Git LFS client to the server
// endpoint for authorization.
type LFSTokenResponse struct {
	Header map[string]string `json:"header"`
	Href   string            `json:"href"`
}

// ErrLFSObjectNotExist is returned from lfs models functions in order
// to differentiate between database and missing object errors.
var ErrLFSObjectNotExist = db.ErrNotExist{Resource: "LFS Meta object"}

// NewLFSMetaObject stores a given populated LFSMetaObject structure in the database
// if it is not already present.
func NewLFSMetaObject(ctx context.Context, repoID int64, p lfs.Pointer) (m *LFSMetaObject, err error) {
	ctx, span := tracer.Start(ctx, "lfs_meta_object_add", trace.WithAttributes(
		attribute.Int64("repo_id", repoID),
		attribute.String("lfs_oid", p.Oid),
		attribute.Int64("lfs_object_size", p.Size),
		attribute.Int64("repo_oid_rows_before", countSQL(ctx, "SELECT COUNT(*) FROM `lfs_meta_object` WHERE repository_id = ? AND oid = ?", repoID, p.Oid)),
	))
	outcome := "failed"
	defer func() {
		if err == nil {
			span.SetAttributes(attribute.Int64("repo_oid_rows_after", countSQL(ctx, "SELECT COUNT(*) FROM `lfs_meta_object` WHERE repository_id = ? AND oid = ?", repoID, p.Oid)))
		}
		endSpan(span, outcome, err)
	}()

	m, exist, err := db.Get[LFSMetaObject](ctx, builder.Eq{"repository_id": repoID, "oid": p.Oid})
	if err != nil {
		return nil, err
	} else if exist {
		span.SetAttributes(attribute.Int64("lfs_object_size_stored", m.Size))
		outcome = "existed"
		return m, nil
	}

	m = &LFSMetaObject{Pointer: p, RepositoryID: repoID}
	if err = db.Insert(ctx, m); err != nil {
		return nil, err
	}
	outcome = "created"
	return m, nil
}

// GetLFSMetaObjectByOid selects a LFSMetaObject entry from database by its OID.
// It may return ErrLFSObjectNotExist or a database error. If the error is nil,
// the returned pointer is a valid LFSMetaObject.
func GetLFSMetaObjectByOid(ctx context.Context, repoID int64, oid string) (*LFSMetaObject, error) {
	if len(oid) == 0 {
		return nil, ErrLFSObjectNotExist
	}

	m, has, err := db.Get[LFSMetaObject](ctx, builder.Eq{"repository_id": repoID, "oid": oid})
	if err != nil {
		return nil, err
	} else if !has {
		return nil, ErrLFSObjectNotExist
	}
	return m, nil
}

// RemoveLFSMetaObjectByOid removes a LFSMetaObject entry from database by its OID.
// It may return ErrLFSObjectNotExist or a database error.
func RemoveLFSMetaObjectByOid(ctx context.Context, repoID int64, oid string) (int64, error) {
	return RemoveLFSMetaObjectByOidFn(ctx, repoID, oid, nil)
}

// RemoveLFSMetaObjectByOidFn removes a LFSMetaObject entry from database by its OID.
// It may return ErrLFSObjectNotExist or a database error. It will run Fn with the current count within the transaction
func RemoveLFSMetaObjectByOidFn(ctx context.Context, repoID int64, oid string, fn func(count int64) error) (_ int64, err error) {
	ctx, span := tracer.Start(ctx, "lfs_meta_object_remove", trace.WithAttributes(
		attribute.Int64("repo_id", repoID),
		attribute.String("lfs_oid", oid),
	))
	outcome := "failed"
	defer func() {
		if err == nil {
			span.SetAttributes(attribute.Int64("repo_oid_rows_after", countSQL(ctx, "SELECT COUNT(*) FROM `lfs_meta_object` WHERE repository_id = ? AND oid = ?", repoID, oid)))
		}
		endSpan(span, outcome, err)
	}()

	if len(oid) == 0 {
		outcome = "refused_empty_oid"
		return 0, ErrLFSObjectNotExist
	}

	return db.WithTx2(ctx, func(ctx context.Context) (int64, error) {
		m := &LFSMetaObject{Pointer: lfs.Pointer{Oid: oid}, RepositoryID: repoID}
		deleted, err := db.DeleteByBean(ctx, m)
		if err != nil {
			return -1, err
		}

		count, err := db.CountByBean(ctx, &LFSMetaObject{Pointer: lfs.Pointer{Oid: oid}})
		if err != nil {
			return count, err
		}
		span.SetAttributes(
			attribute.Int64("lfs_meta_objects_deleted", deleted),
			attribute.Int64("oid_references_left", count),
		)
		outcome = "done"

		if fn != nil {
			if err := fn(count); err != nil {
				return count, err
			}
		}

		return count, nil
	})
}

// GetLFSMetaObjects returns all LFSMetaObjects associated with a repository
func GetLFSMetaObjects(ctx context.Context, repoID int64, page, pageSize int) ([]*LFSMetaObject, error) {
	sess := db.GetEngine(ctx)

	if page >= 0 && pageSize > 0 {
		start := 0
		if page > 0 {
			start = (page - 1) * pageSize
		}
		sess.Limit(pageSize, start)
	}
	lfsObjects := make([]*LFSMetaObject, 0, pageSize)
	return lfsObjects, sess.Find(&lfsObjects, &LFSMetaObject{RepositoryID: repoID})
}

// CountLFSMetaObjects returns a count of all LFSMetaObjects associated with a repository
func CountLFSMetaObjects(ctx context.Context, repoID int64) (int64, error) {
	return db.GetEngine(ctx).Count(&LFSMetaObject{RepositoryID: repoID})
}

// LFSObjectAccessible checks if a provided Oid is accessible to the user
func LFSObjectAccessible(ctx context.Context, user *user_model.User, oid string) (accessible bool, err error) {
	ctx, span := tracer.Start(ctx, "lfs_object_access_check", trace.WithAttributes(
		attribute.Int64("actor_id", user.ID),
		attribute.Bool("actor_is_admin", user.IsAdmin),
		attribute.String("lfs_oid", oid),
		// counted apart from the access query: every repository holding the object
		attribute.Int64("lfs_object_repos_total", countSQL(ctx, "SELECT COUNT(*) FROM `lfs_meta_object` WHERE oid = ?", oid)),
	))
	var count int64
	defer func() {
		span.SetAttributes(attribute.Int64("lfs_object_repos_accessible", count))
		endSpan(span, util.Iif(accessible, "accessible", "inaccessible"), err)
	}()
	if user.IsAdmin {
		count, err = db.GetEngine(ctx).Count(&LFSMetaObject{Pointer: lfs.Pointer{Oid: oid}})
		return count > 0, err
	}
	// LFS objects are repository code content, so authorization must require
	// Code-unit access; other unit accesses (e.g. Issues) must not authorize
	// reuse of an existing LFS object across repositories.
	cond := repo_model.AccessibleRepositoryCondition(user, unit.TypeCode)
	count, err = db.GetEngine(ctx).Where(cond).Join("INNER", "repository", "`lfs_meta_object`.repository_id = `repository`.id").Count(&LFSMetaObject{Pointer: lfs.Pointer{Oid: oid}})
	return count > 0, err
}

// ExistsLFSObject checks if a provided Oid exists within the DB
func ExistsLFSObject(ctx context.Context, oid string) (bool, error) {
	return db.GetEngine(ctx).Exist(&LFSMetaObject{Pointer: lfs.Pointer{Oid: oid}})
}

// LFSAutoAssociate auto associates accessible LFSMetaObjects
func LFSAutoAssociate(ctx context.Context, metas []*LFSMetaObject, user *user_model.User, repoID int64) (err error) {
	ctx, span := tracer.Start(ctx, "lfs_auto_associate", trace.WithAttributes(
		attribute.Int64("repo_id", repoID),
		attribute.Int64("actor_id", user.ID),
		attribute.Bool("actor_is_admin", user.IsAdmin),
		attribute.Int64("lfs_objects_requested", int64(len(metas))),
		attribute.Int64("repo_lfs_objects_before", countSQL(ctx, "SELECT COUNT(*) FROM `lfs_meta_object` WHERE repository_id = ?", repoID)),
	))
	outcome := "failed"
	defer func() {
		if err == nil {
			span.SetAttributes(attribute.Int64("repo_lfs_objects_after", countSQL(ctx, "SELECT COUNT(*) FROM `lfs_meta_object` WHERE repository_id = ?", repoID)))
		}
		endSpan(span, outcome, err)
	}()

	return db.WithTx(ctx, func(ctx context.Context) error {
		oids := make([]any, len(metas))
		oidMap := make(map[string]*LFSMetaObject, len(metas))
		for i, meta := range metas {
			oids[i] = meta.Oid
			oidMap[meta.Oid] = meta
		}

		if !user.IsAdmin {
			newMetas := make([]*LFSMetaObject, 0, len(metas))
			cond := builder.In(
				"`lfs_meta_object`.repository_id",
				builder.Select("`repository`.id").From("repository").Where(repo_model.AccessibleRepositoryCondition(user, unit.TypeCode)),
			)
			if err := db.GetEngine(ctx).Cols("oid").Where(cond).In("oid", oids...).GroupBy("oid").Find(&newMetas); err != nil {
				return err
			}
			span.SetAttributes(
				attribute.Int64("lfs_oids_requested", int64(len(oidMap))),
				attribute.Int64("lfs_oids_accessible", int64(len(newMetas))),
			)
			if len(newMetas) != len(oidMap) {
				outcome = "refused_inaccessible"
				return fmt.Errorf("unable collect all LFS objects from database, expected %d, actually %d", len(oidMap), len(newMetas))
			}
			for i := range newMetas {
				newMetas[i].Size = oidMap[newMetas[i].Oid].Size
				newMetas[i].RepositoryID = repoID
			}
			if err := db.Insert(ctx, newMetas); err != nil {
				return err
			}
			outcome = "done"
			return nil
		}

		// admin can associate any LFS object to any repository, and we do not care about errors (eg: duplicated unique key),
		// even if error occurs, it won't hurt users and won't make things worse
		var insertFailed int64
		for i := range metas {
			p := lfs.Pointer{Oid: metas[i].Oid, Size: metas[i].Size}
			if err := db.Insert(ctx, &LFSMetaObject{
				Pointer:      p,
				RepositoryID: repoID,
			}); err != nil {
				insertFailed++
				log.Warn("failed to insert LFS meta object %-v for repo_id: %d into database, err=%v", p, repoID, err)
			}
		}
		span.SetAttributes(attribute.Int64("lfs_objects_insert_failed", insertFailed))
		outcome = "done"
		return nil
	})
}

// CopyLFS copies LFS data from one repo to another
func CopyLFS(ctx context.Context, newRepo, oldRepo *repo_model.Repository) (err error) {
	ctx, span := tracer.Start(ctx, "lfs_meta_objects_copy", trace.WithAttributes(
		attribute.Int64("repo_id", newRepo.ID),
		attribute.Int64("source_repo_id", oldRepo.ID),
	))
	outcome := "failed"
	var inserted int64
	defer func() {
		span.SetAttributes(attribute.Int64("lfs_objects_inserted", inserted))
		if err == nil {
			span.SetAttributes(attribute.Int64("repo_lfs_objects_after", countSQL(ctx, "SELECT COUNT(*) FROM `lfs_meta_object` WHERE repository_id = ?", newRepo.ID)))
		}
		endSpan(span, outcome, err)
	}()

	var lfsObjects []*LFSMetaObject
	if err := db.GetEngine(ctx).Where("repository_id=?", oldRepo.ID).Find(&lfsObjects); err != nil {
		return err
	}
	span.SetAttributes(attribute.Int64("source_lfs_objects", int64(len(lfsObjects))))

	for _, v := range lfsObjects {
		v.ID = 0
		v.RepositoryID = newRepo.ID
		if err := db.Insert(ctx, v); err != nil {
			return err
		}
		inserted++
	}

	outcome = "done"
	return nil
}

// GetRepoLFSSize return a repository's lfs files size
func GetRepoLFSSize(ctx context.Context, repoID int64) (int64, error) {
	lfsSize, err := db.GetEngine(ctx).Where("repository_id = ?", repoID).SumInt(new(LFSMetaObject), "size")
	if err != nil {
		return 0, fmt.Errorf("updateSize: GetLFSMetaObjects: %w", err)
	}
	return lfsSize, nil
}

// IterateRepositoryIDsWithLFSMetaObjects iterates across the repositories that have LFSMetaObjects
func IterateRepositoryIDsWithLFSMetaObjects(ctx context.Context, f func(ctx context.Context, repoID, count int64) error) error {
	batchSize := setting.Database.IterateBufferSize
	sess := db.GetEngine(ctx)
	id := int64(0)
	type RepositoryCount struct {
		RepositoryID int64
		Count        int64
	}
	for {
		counts := make([]*RepositoryCount, 0, batchSize)
		sess.Select("repository_id, COUNT(id) AS count").
			Table("lfs_meta_object").
			Where("repository_id > ?", id).
			GroupBy("repository_id").
			OrderBy("repository_id ASC")

		if err := sess.Limit(batchSize, 0).Find(&counts); err != nil {
			return err
		}
		if len(counts) == 0 {
			return nil
		}

		for _, count := range counts {
			if err := f(ctx, count.RepositoryID, count.Count); err != nil {
				return err
			}
		}
		id = counts[len(counts)-1].RepositoryID
	}
}

// IterateLFSMetaObjectsForRepoOptions provides options for IterateLFSMetaObjectsForRepo
type IterateLFSMetaObjectsForRepoOptions struct {
	OlderThan               timeutil.TimeStamp
	UpdatedLessRecentlyThan timeutil.TimeStamp
}

// IterateLFSMetaObjectsForRepo provides a iterator for LFSMetaObjects per Repo
func IterateLFSMetaObjectsForRepo(ctx context.Context, repoID int64, f func(context.Context, *LFSMetaObject, int64) error, opts *IterateLFSMetaObjectsForRepoOptions) error {
	batchSize := setting.Database.IterateBufferSize
	engine := db.GetEngine(ctx)
	type CountLFSMetaObject struct {
		Count         int64
		LFSMetaObject `xorm:"extends"`
	}

	lastID := int64(0)

	for {
		beans := make([]*CountLFSMetaObject, 0, batchSize)
		sess := engine.Table("lfs_meta_object").Select("`lfs_meta_object`.*, COUNT(`l1`.oid) AS `count`").
			Join("INNER", "`lfs_meta_object` AS l1", "`lfs_meta_object`.oid = `l1`.oid").
			Where("`lfs_meta_object`.repository_id = ?", repoID)
		if !opts.OlderThan.IsZero() {
			sess.And("`lfs_meta_object`.created_unix < ?", opts.OlderThan)
		}
		if !opts.UpdatedLessRecentlyThan.IsZero() {
			sess.And("`lfs_meta_object`.updated_unix < ?", opts.UpdatedLessRecentlyThan)
		}
		sess.GroupBy("`lfs_meta_object`.id").
			And("`lfs_meta_object`.id > ?", lastID).
			OrderBy("`lfs_meta_object`.id ASC")

		if err := sess.Limit(batchSize).Find(&beans); err != nil {
			return err
		}
		if len(beans) == 0 {
			return nil
		}

		for _, bean := range beans {
			if err := f(ctx, &bean.LFSMetaObject, bean.Count); err != nil {
				return err
			}
		}
		lastID = beans[len(beans)-1].ID
	}
}

// MarkLFSMetaObject updates the updated time for the provided LFSMetaObject
func MarkLFSMetaObject(ctx context.Context, id int64) error {
	obj := &LFSMetaObject{
		UpdatedUnix: timeutil.TimeStampNow(),
	}
	count, err := db.GetEngine(ctx).ID(id).Update(obj)
	if count != 1 {
		log.Error("Unexpectedly updated %d LFSMetaObjects with ID: %d", count, id)
		if err == nil { // called per object in repo_lfs_gc's loop, so the miss fails that span
			span := trace.SpanFromContext(ctx)
			span.RecordError(fmt.Errorf("marking LFS meta object %d as used updated %d rows", id, count))
			span.SetStatus(codes.Error, "LFS meta object not marked as used")
		}
	}
	return err
}
