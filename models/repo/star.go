// Copyright 2016 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"context"

	"gitea.dev/models/db"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/timeutil"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"xorm.io/builder"
)

// Star represents a starred repo by a user.
type Star struct {
	ID          int64              `xorm:"pk autoincr"`
	UID         int64              `xorm:"UNIQUE(s)"`
	RepoID      int64              `xorm:"UNIQUE(s)"`
	CreatedUnix timeutil.TimeStamp `xorm:"INDEX created"`
}

func init() {
	db.RegisterModel(new(Star))
}

// StarRepo or unstar repository.
func StarRepo(ctx context.Context, doer *user_model.User, repo *Repository, star bool) (err error) {
	ctx, span := tracer.Start(ctx, "repo_star", trace.WithAttributes(
		attribute.Int64("actor_id", doer.ID),
		attribute.Int64("repo_id", repo.ID),
		attribute.Int64("owner_id", repo.OwnerID),
		attribute.Bool("star_requested", star),
	))
	outcome := "failed"
	defer func() { endSpan(span, outcome, err) }()

	return db.WithTx(ctx, func(ctx context.Context) (txErr error) {
		staring := IsStaring(ctx, doer.ID, repo.ID)
		span.SetAttributes(
			attribute.Bool("starred_before", staring),
			attribute.Int64("repo_num_stars_before", countSQL(ctx, "SELECT num_stars FROM `repository` WHERE id = ?", repo.ID)),
			attribute.Int64("user_num_stars_before", countSQL(ctx, "SELECT num_stars FROM `user` WHERE id = ?", doer.ID)),
		)
		defer func() {
			if txErr != nil {
				return
			}
			span.SetAttributes(
				attribute.Int64("star_rows_after", countSQL(ctx, "SELECT COUNT(*) FROM `star` WHERE uid = ? AND repo_id = ?", doer.ID, repo.ID)),
				attribute.Int64("repo_num_stars_after", countSQL(ctx, "SELECT num_stars FROM `repository` WHERE id = ?", repo.ID)),
				attribute.Int64("user_num_stars_after", countSQL(ctx, "SELECT num_stars FROM `user` WHERE id = ?", doer.ID)),
			)
		}()

		if star {
			blocked := user_model.IsUserBlockedBy(ctx, doer, repo.OwnerID)
			span.SetAttributes(attribute.Bool("actor_blocked_by_owner", blocked))
			if blocked {
				outcome = "refused_blocked"
				return user_model.ErrBlockedUser
			}

			if staring {
				outcome = "skipped_unchanged"
				return nil
			}

			if err := db.Insert(ctx, &Star{UID: doer.ID, RepoID: repo.ID}); err != nil {
				return err
			}
			if _, err := db.Exec(ctx, "UPDATE `repository` SET num_stars = num_stars + 1 WHERE id = ?", repo.ID); err != nil {
				return err
			}
			if _, err := db.Exec(ctx, "UPDATE `user` SET num_stars = num_stars + 1 WHERE id = ?", doer.ID); err != nil {
				return err
			}
		} else {
			if !staring {
				outcome = "skipped_unchanged"
				return nil
			}

			if _, err := db.DeleteByBean(ctx, &Star{UID: doer.ID, RepoID: repo.ID}); err != nil {
				return err
			}
			if _, err := db.Exec(ctx, "UPDATE `repository` SET num_stars = num_stars - 1 WHERE id = ?", repo.ID); err != nil {
				return err
			}
			if _, err := db.Exec(ctx, "UPDATE `user` SET num_stars = num_stars - 1 WHERE id = ?", doer.ID); err != nil {
				return err
			}
		}

		outcome = "done"
		return nil
	})
}

// IsStaring checks if user has starred given repository.
func IsStaring(ctx context.Context, userID, repoID int64) bool {
	has, _ := db.Exist[Star](ctx, builder.Eq{"uid": userID, "repo_id": repoID})
	return has
}

// GetStargazers returns the users that starred the repo.
func GetStargazers(ctx context.Context, repo *Repository, opts db.ListOptions) ([]*user_model.User, error) {
	sess := db.GetEngine(ctx).Where("star.repo_id = ?", repo.ID).
		Join("LEFT", "star", "`user`.id = star.uid")
	if opts.Page > 0 {
		db.SetSessionPagination(sess, &opts)

		users := make([]*user_model.User, 0, opts.PageSize)
		return users, sess.Find(&users)
	}

	users := make([]*user_model.User, 0, 8)
	return users, sess.Find(&users)
}

// ClearRepoStars clears all stars for a repository and from the user that starred it.
// Used when a repository is set to private.
func ClearRepoStars(ctx context.Context, repoID int64) (err error) {
	ctx, span := tracer.Start(ctx, "repo_stars_clear", trace.WithAttributes(
		attribute.Int64("repo_id", repoID),
		attribute.Int64("star_rows_before", countSQL(ctx, "SELECT COUNT(*) FROM `star` WHERE repo_id = ?", repoID)),
		attribute.Int64("repo_num_stars_before", countSQL(ctx, "SELECT num_stars FROM `repository` WHERE id = ?", repoID)),
	))
	outcome := "failed"
	defer func() {
		if err == nil {
			span.SetAttributes(
				attribute.Int64("star_rows_after", countSQL(ctx, "SELECT COUNT(*) FROM `star` WHERE repo_id = ?", repoID)),
				attribute.Int64("repo_num_stars_after", countSQL(ctx, "SELECT num_stars FROM `repository` WHERE id = ?", repoID)),
			)
		}
		endSpan(span, outcome, err)
	}()

	if _, err = db.Exec(ctx, "UPDATE `user` SET num_stars=num_stars-1 WHERE id IN (SELECT `uid` FROM `star` WHERE repo_id = ?)", repoID); err != nil {
		return err
	}

	if _, err = db.Exec(ctx, "UPDATE `repository` SET num_stars = 0 WHERE id = ?", repoID); err != nil {
		return err
	}

	if err = db.DeleteBeans(ctx, Star{RepoID: repoID}); err != nil {
		return err
	}
	outcome = "done"
	return nil
}
