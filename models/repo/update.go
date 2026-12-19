// Copyright 2021 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"context"
	"fmt"
	"slices"
	"time"

	"gitea.dev/models/db"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// UpdateRepositoryOwnerNames updates repository owner_names (this should only be used when the ownerName has changed case)
func UpdateRepositoryOwnerNames(ctx context.Context, ownerID int64, ownerName string) (err error) {
	ctx, span := tracer.Start(ctx, "repo_owner_name_recase", trace.WithAttributes(
		attribute.Int64("owner_id", ownerID),
		attribute.Int64("owner_repo_rows", countSQL(ctx, "SELECT COUNT(*) FROM `repository` WHERE owner_id = ?", ownerID)),
	))
	outcome := "failed"
	defer func() {
		if err == nil && outcome == "done" {
			span.SetAttributes(attribute.Int64("owner_repo_rows_named_after", countSQL(ctx, "SELECT COUNT(*) FROM `repository` WHERE owner_id = ? AND owner_name = ?", ownerID, ownerName)))
		}
		endSpan(span, outcome, err)
	}()
	if ownerID == 0 {
		outcome = "skipped_no_owner"
		return nil
	}

	if _, err = db.GetEngine(ctx).Where("owner_id = ?", ownerID).Cols("owner_name").NoAutoTime().Update(&Repository{
		OwnerName: ownerName,
	}); err != nil {
		return err
	}
	outcome = "done"
	return nil
}

// UpdateRepositoryUpdatedTime updates a repository's updated time
func UpdateRepositoryUpdatedTime(ctx context.Context, repoID int64, updateTime time.Time) (err error) {
	ctx, span := tracer.Start(ctx, "repo_updated_time_set", trace.WithAttributes(
		attribute.Int64("repo_id", repoID),
		attribute.Int64("repo_updated_unix_requested", updateTime.Unix()),
	))
	outcome := "failed"
	defer func() {
		if err == nil {
			span.SetAttributes(
				attribute.Int64("repo_rows_for_id_after", countSQL(ctx, "SELECT COUNT(*) FROM `repository` WHERE id = ?", repoID)),
				attribute.Int64("repo_updated_unix_after", countSQL(ctx, "SELECT updated_unix FROM `repository` WHERE id = ?", repoID)),
			)
		}
		endSpan(span, outcome, err)
	}()
	if _, err = db.GetEngine(ctx).Exec("UPDATE repository SET updated_unix = ? WHERE id = ?", updateTime.Unix(), repoID); err != nil {
		return err
	}
	outcome = "done"
	return nil
}

// UpdateRepositoryColsWithAutoTime updates repository's columns and the timestamp fields automatically
func UpdateRepositoryColsWithAutoTime(ctx context.Context, repo *Repository, colName string, moreColNames ...string) error {
	return updateRepositoryCols(ctx, repo, true, append([]string{colName}, moreColNames...))
}

// UpdateRepositoryColsNoAutoTime updates repository's columns, doesn't change timestamp field automatically
func UpdateRepositoryColsNoAutoTime(ctx context.Context, repo *Repository, colName string, moreColNames ...string) error {
	return updateRepositoryCols(ctx, repo, false, append([]string{colName}, moreColNames...))
}

func updateRepositoryCols(ctx context.Context, repo *Repository, autoTime bool, cols []string) (err error) {
	writesPrivate, writesStatus := slices.Contains(cols, "is_private"), slices.Contains(cols, "status")
	ctx, span := tracer.Start(ctx, "repo_cols_update", trace.WithAttributes(
		attribute.Int64("repo_id", repo.ID),
		attribute.StringSlice("repo_columns", cols),
	))
	isPrivate := func() bool {
		return countSQL(ctx, "SELECT COUNT(*) FROM `repository` WHERE id = ? AND is_private = ?", repo.ID, true) == 1
	}
	if writesPrivate {
		span.SetAttributes(attribute.Bool("repo_private_requested", repo.IsPrivate), attribute.Bool("repo_private_before", isPrivate()))
	}
	if writesStatus {
		span.SetAttributes(attribute.Int64("repo_status_requested", int64(repo.Status)),
			attribute.Int64("repo_status_before", countSQL(ctx, "SELECT status FROM `repository` WHERE id = ?", repo.ID)))
	}
	outcome := "failed"
	defer func() {
		if err == nil && writesPrivate {
			span.SetAttributes(attribute.Bool("repo_private_after", isPrivate()))
		}
		if err == nil && writesStatus {
			span.SetAttributes(attribute.Int64("repo_status_after", countSQL(ctx, "SELECT status FROM `repository` WHERE id = ?", repo.ID)))
		}
		endSpan(span, outcome, err)
	}()

	sess := db.GetEngine(ctx).ID(repo.ID).Cols(cols...)
	if !autoTime {
		sess = sess.NoAutoTime()
	}
	if _, err = sess.Update(repo); err != nil {
		return err
	}
	outcome = "done"
	return nil
}

// ErrReachLimitOfRepo represents a "ReachLimitOfRepo" kind of error.
type ErrReachLimitOfRepo struct {
	Limit int
}

// IsErrReachLimitOfRepo checks if an error is a ErrReachLimitOfRepo.
func IsErrReachLimitOfRepo(err error) bool {
	_, ok := err.(ErrReachLimitOfRepo)
	return ok
}

func (err ErrReachLimitOfRepo) Error() string {
	return fmt.Sprintf("user has reached maximum limit of repositories [limit: %d]", err.Limit)
}

func (err ErrReachLimitOfRepo) Unwrap() error {
	return util.ErrPermissionDenied
}

// ErrRepoAlreadyExist represents a "RepoAlreadyExist" kind of error.
type ErrRepoAlreadyExist struct {
	Uname string
	Name  string
}

// IsErrRepoAlreadyExist checks if an error is a ErrRepoAlreadyExist.
func IsErrRepoAlreadyExist(err error) bool {
	_, ok := err.(ErrRepoAlreadyExist)
	return ok
}

func (err ErrRepoAlreadyExist) Error() string {
	return fmt.Sprintf("repository already exists [owner: %s, repo: %s]", err.Uname, err.Name)
}

func (err ErrRepoAlreadyExist) Unwrap() error {
	return util.ErrAlreadyExist
}

// ErrRepoFilesAlreadyExist represents a "RepoFilesAlreadyExist" kind of error.
type ErrRepoFilesAlreadyExist struct {
	Uname string
	Name  string
}

// IsErrRepoFilesAlreadyExist checks if an error is a ErrRepoAlreadyExist.
func IsErrRepoFilesAlreadyExist(err error) bool {
	_, ok := err.(ErrRepoFilesAlreadyExist)
	return ok
}

func (err ErrRepoFilesAlreadyExist) Error() string {
	return fmt.Sprintf("repository files already exist [uname: %s, name: %s]", err.Uname, err.Name)
}

func (err ErrRepoFilesAlreadyExist) Unwrap() error {
	return util.ErrAlreadyExist
}

// UpdateRepoSize updates the repository size, calculating it using getDirectorySize
func UpdateRepoSize(ctx context.Context, repoID, gitSize, lfsSize int64) (err error) {
	ctx, span := tracer.Start(ctx, "repo_size_update", trace.WithAttributes(
		attribute.Int64("repo_id", repoID),
		attribute.Int64("git_size_requested", gitSize),
		attribute.Int64("lfs_size_requested", lfsSize),
	))
	outcome := "failed"
	defer func() {
		if err == nil {
			span.SetAttributes(
				attribute.Int64("repo_size_after", countSQL(ctx, "SELECT size FROM `repository` WHERE id = ?", repoID)),
				attribute.Int64("git_size_after", countSQL(ctx, "SELECT git_size FROM `repository` WHERE id = ?", repoID)),
				attribute.Int64("lfs_size_after", countSQL(ctx, "SELECT lfs_size FROM `repository` WHERE id = ?", repoID)),
			)
		}
		endSpan(span, outcome, err)
	}()
	if _, err = db.GetEngine(ctx).ID(repoID).Cols("size", "git_size", "lfs_size").NoAutoTime().Update(&Repository{
		Size:    gitSize + lfsSize,
		GitSize: gitSize,
		LFSSize: lfsSize,
	}); err != nil {
		return err
	}
	outcome = "done"
	return nil
}
