// Copyright 2017 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package user

import (
	"context"
	"strings"

	"gitea.dev/models/db"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"xorm.io/builder"
)

// Follow represents relations of user and their followers.
type Follow struct {
	ID          int64              `xorm:"pk autoincr"`
	UserID      int64              `xorm:"UNIQUE(follow)"`
	FollowID    int64              `xorm:"UNIQUE(follow)"`
	CreatedUnix timeutil.TimeStamp `xorm:"INDEX created"`
}

func init() {
	db.RegisterModel(new(Follow))
}

// IsFollowing returns true if user is following followID.
func IsFollowing(ctx context.Context, userID, followID int64) bool {
	has, _ := db.Exist[Follow](ctx, builder.Eq{"user_id": userID, "follow_id": followID})
	return has
}

// FollowUser marks someone be another's follower.
func FollowUser(ctx context.Context, user, follow *User) (err error) {
	ctx, span := tracer.Start(ctx, "user_follow", trace.WithAttributes(
		attribute.Int64("actor_id", user.ID),
		attribute.Int64("user_id", follow.ID),
		attribute.Int64("user_type", int64(follow.Type)),
	))
	outcome := "failed"
	defer func() {
		span.SetAttributes(attribute.String("outcome", outcome))
		endSpan(span, util.Iif(strings.HasPrefix(outcome, "refused"), nil, err))
	}()
	if !follow.IsFollowable() {
		outcome = "refused_not_followable"
		return util.NewInvalidArgumentErrorf("user %d can not be followed", follow.ID)
	}
	if user.ID == follow.ID {
		outcome = "skipped_self"
		return nil
	}
	if IsFollowing(ctx, user.ID, follow.ID) {
		outcome = "skipped_already_following"
		return nil
	}

	if IsUserBlockedBy(ctx, user, follow.ID) || IsUserBlockedBy(ctx, follow, user.ID) {
		outcome = "refused_blocked"
		return ErrBlockedUser
	}

	followersBefore, followingBefore, err := followCounts(ctx, follow.ID, user.ID)
	if err != nil {
		return err
	}
	defer func() {
		if err == nil {
			followersAfter, followingAfter, err := followCounts(ctx, follow.ID, user.ID)
			if err == nil {
				span.SetAttributes(
					attribute.Int64("followers_before", followersBefore),
					attribute.Int64("followers_after", followersAfter),
					attribute.Int64("following_before", followingBefore),
					attribute.Int64("following_after", followingAfter),
				)
			}
			outcome = "followed"
		}
	}()

	return db.WithTx(ctx, func(ctx context.Context) error {
		if err = db.Insert(ctx, &Follow{UserID: user.ID, FollowID: follow.ID}); err != nil {
			return err
		}

		if _, err = db.Exec(ctx, "UPDATE `user` SET num_followers = num_followers + 1 WHERE id = ?", follow.ID); err != nil {
			return err
		}

		if _, err = db.Exec(ctx, "UPDATE `user` SET num_following = num_following + 1 WHERE id = ?", user.ID); err != nil {
			return err
		}
		return nil
	})
}

// UnfollowUser unmarks someone as another's follower.
func UnfollowUser(ctx context.Context, userID, followID int64) (err error) {
	ctx, span := tracer.Start(ctx, "user_unfollow", trace.WithAttributes(
		attribute.Int64("actor_id", userID),
		attribute.Int64("user_id", followID),
	))
	outcome := "failed"
	defer func() {
		span.SetAttributes(attribute.String("outcome", outcome))
		endSpan(span, err)
	}()
	if userID == followID || !IsFollowing(ctx, userID, followID) {
		outcome = "skipped_not_following"
		return nil
	}

	followersBefore, followingBefore, err := followCounts(ctx, followID, userID)
	if err != nil {
		return err
	}
	defer func() {
		if err == nil {
			followersAfter, followingAfter, err := followCounts(ctx, followID, userID)
			if err == nil {
				span.SetAttributes(
					attribute.Int64("followers_before", followersBefore),
					attribute.Int64("followers_after", followersAfter),
					attribute.Int64("following_before", followingBefore),
					attribute.Int64("following_after", followingAfter),
					attribute.Bool("follow_row_left", IsFollowing(ctx, userID, followID)),
				)
			}
			outcome = "unfollowed"
		}
	}()

	return db.WithTx(ctx, func(ctx context.Context) error {
		if _, err = db.DeleteByBean(ctx, &Follow{UserID: userID, FollowID: followID}); err != nil {
			return err
		}

		if _, err = db.Exec(ctx, "UPDATE `user` SET num_followers = num_followers - 1 WHERE id = ?", followID); err != nil {
			return err
		}

		if _, err = db.Exec(ctx, "UPDATE `user` SET num_following = num_following - 1 WHERE id = ?", userID); err != nil {
			return err
		}
		return nil
	})
}

// followCounts reads the stored follower count of the followed user and following count of the follower.
func followCounts(ctx context.Context, followedID, followerID int64) (followers, following int64, err error) {
	followed, _, err := db.Get[User](ctx, builder.Eq{"id": followedID})
	if err != nil {
		return 0, 0, err
	}
	follower, _, err := db.Get[User](ctx, builder.Eq{"id": followerID})
	if err != nil {
		return 0, 0, err
	}
	if followed != nil {
		followers = int64(followed.NumFollowers)
	}
	if follower != nil {
		following = int64(follower.NumFollowing)
	}
	return followers, following, nil
}
