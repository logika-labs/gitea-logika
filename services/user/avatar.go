// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package user

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"gitea.dev/models/db"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/avatar"
	"gitea.dev/modules/log"
	"gitea.dev/modules/storage"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// UploadAvatar saves custom avatar for user.
func UploadAvatar(ctx context.Context, u *user_model.User, data []byte) (err error) {
	ctx, span := tracer.Start(ctx, "user_avatar_upload", trace.WithAttributes(
		attribute.Int64("user_id", u.ID),
		attribute.Int64("avatar_bytes", int64(len(data))),
	))
	outcome := "failed"
	defer func() {
		if outcome == "uploaded" {
			span.SetAttributes(
				attribute.Bool("use_custom_avatar_after", u.UseCustomAvatar),
				attribute.Bool("avatar_hash_set", u.Avatar != ""),
				attribute.Int64("avatar_object_bytes_after", avatarObjectBytes(u.CustomAvatarRelativePath())),
			)
		}
		span.SetAttributes(attribute.String("outcome", outcome))
		endSpan(span, util.Iif(outcome == "refused_invalid_image", nil, err))
	}()
	avatarData, err := avatar.ProcessAvatarImage(data)
	if err != nil {
		outcome = "refused_invalid_image"
		return fmt.Errorf("UploadAvatar: failed to process user avatar image: %w", err)
	}

	err = db.WithTx(ctx, func(ctx context.Context) error {
		u.UseCustomAvatar = true
		u.Avatar = avatar.HashAvatar(u.ID, data)
		if err = user_model.UpdateUserCols(ctx, u, "use_custom_avatar", "avatar"); err != nil {
			return fmt.Errorf("UploadAvatar: failed to update user avatar: %w", err)
		}

		if err := storage.SaveFrom(storage.Avatars, u.CustomAvatarRelativePath(), func(w io.Writer) error {
			_, err := w.Write(avatarData)
			return err
		}); err != nil {
			return fmt.Errorf("UploadAvatar: failed to save user avatar %s: %w", u.CustomAvatarRelativePath(), err)
		}

		return nil
	})
	if err == nil {
		outcome = "uploaded"
	}
	return err
}

// DeleteAvatar deletes the user's custom avatar.
func DeleteAvatar(ctx context.Context, u *user_model.User) (err error) {
	aPath := u.CustomAvatarRelativePath()
	log.Trace("DeleteAvatar[%d]: %s", u.ID, aPath)
	ctx, span := tracer.Start(ctx, "user_avatar_delete", trace.WithAttributes(
		attribute.Int64("user_id", u.ID),
		attribute.Bool("avatar_hash_set_before", u.Avatar != ""),
		attribute.Int64("avatar_object_bytes_before", avatarObjectBytes(aPath)),
	))
	defer func() {
		span.SetAttributes(attribute.String("outcome", util.Iif(err == nil, "deleted", "failed")))
		if err == nil {
			stored, getErr := user_model.GetUserByID(ctx, u.ID)
			if getErr == nil {
				span.SetAttributes(attribute.Bool("use_custom_avatar_after", stored.UseCustomAvatar), attribute.Bool("avatar_hash_set", stored.Avatar != ""))
			}
			span.SetAttributes(attribute.Int64("avatar_object_bytes_after", avatarObjectBytes(aPath)))
		}
		endSpan(span, err)
	}()

	return db.WithTx(ctx, func(ctx context.Context) error {
		hasAvatar := len(u.Avatar) > 0
		u.UseCustomAvatar = false
		u.Avatar = ""
		if _, err := db.GetEngine(ctx).ID(u.ID).Cols("avatar, use_custom_avatar").Update(u); err != nil {
			return fmt.Errorf("DeleteAvatar: %w", err)
		}

		if hasAvatar {
			if err := storage.Avatars.Delete(aPath); err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					return fmt.Errorf("failed to remove %s: %w", aPath, err)
				}
				log.Warn("Deleting avatar %s but it doesn't exist", aPath)
			}
		}

		return nil
	})
}

// avatarObjectBytes is the size of the stored avatar object, 0 when there is none
func avatarObjectBytes(path string) int64 {
	if path == "" {
		return 0
	}
	info, err := storage.Avatars.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}
