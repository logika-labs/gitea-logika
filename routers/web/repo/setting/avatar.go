// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package setting

import (
	"errors"
	"fmt"
	"io"

	"gitea.dev/modules/log"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/typesniffer"
	"gitea.dev/modules/web"
	"gitea.dev/routers/web/repo/repotrace"
	"gitea.dev/services/context"
	"gitea.dev/services/forms"
	repo_service "gitea.dev/services/repository"

	"go.opentelemetry.io/otel/attribute"
)

// UpdateAvatarSetting update repo's avatar
func UpdateAvatarSetting(ctx *context.Context, form forms.AvatarForm) error {
	ctxRepo := ctx.Repo.Repository
	span := repotrace.CurrentRepoHandler(ctx)
	if form.Avatar == nil {
		span.Outcome("skipped_no_file")
		// No avatar is uploaded and we not removing it here.
		// No random avatar generated here.
		// Just exit, no action.
		if ctxRepo.CustomAvatarRelativePath() == "" {
			log.Trace("No avatar was uploaded for repo: %d. Default icon will appear instead.", ctxRepo.ID)
		}
		return nil
	}

	r, err := form.Avatar.Open()
	if err != nil {
		span.Fail(err)
		return fmt.Errorf("Avatar.Open: %w", err)
	}
	defer r.Close()

	span.Span.SetAttributes(attribute.Int64("avatar_size", form.Avatar.Size), attribute.Int64("avatar_max_size", setting.Avatar.MaxFileSize))
	if form.Avatar.Size > setting.Avatar.MaxFileSize {
		span.Refuse("too_big")
		return errors.New(ctx.Locale.TrString("settings.uploaded_avatar_is_too_big", form.Avatar.Size/1024, setting.Avatar.MaxFileSize/1024))
	}

	data, err := io.ReadAll(r)
	if err != nil {
		span.Fail(err)
		return fmt.Errorf("io.ReadAll: %w", err)
	}
	st := typesniffer.DetectContentType(data)
	if !(st.IsImage() && !st.IsSvgImage()) {
		span.Refuse("not_an_image")
		return errors.New(ctx.Locale.TrString("settings.uploaded_avatar_not_a_image"))
	}
	if err = repo_service.UploadAvatar(ctx, ctxRepo, data); err != nil {
		span.Fail(err)
		return fmt.Errorf("UploadAvatar: %w", err)
	}
	return nil
}

// SettingsAvatar save new POSTed repository avatar
func SettingsAvatar(ctx *context.Context) {
	span := repotrace.StartSettingWrite(ctx, "avatar")
	defer span.End()

	form := web.GetForm[*forms.AvatarForm](ctx)
	if err := UpdateAvatarSetting(ctx, *form); err != nil {
		ctx.Flash.Error(err.Error())
	} else {
		logAvatarStored(ctx)
		ctx.Flash.Success(ctx.Tr("repo.settings.update_avatar_success"))
	}
	ctx.Redirect(ctx.Repo.RepoLink + "/settings")
}

// SettingsDeleteAvatar delete repository avatar
func SettingsDeleteAvatar(ctx *context.Context) {
	span := repotrace.StartSettingWrite(ctx, "avatar_delete")
	defer span.End()

	if err := repo_service.DeleteAvatar(ctx, ctx.Repo.Repository); err != nil {
		span.Fail(err)
		ctx.Flash.Error(fmt.Sprintf("DeleteAvatar: %v", err))
	}
	logAvatarStored(ctx)
	ctx.JSONRedirect(ctx.Repo.RepoLink + "/settings")
}
