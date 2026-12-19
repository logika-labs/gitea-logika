// Copyright 2020 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package setting

import (
	repo_model "gitea.dev/models/repo"
	"gitea.dev/modules/git"
	"gitea.dev/modules/git/gitrepo"
	"gitea.dev/modules/setting"
	"gitea.dev/routers/web/webop"
	"gitea.dev/services/context"
	repo_service "gitea.dev/services/repository"

	"go.opentelemetry.io/otel/attribute"
)

// AdoptOrDeleteRepository adopts or deletes a repository
func AdoptOrDeleteRepository(ctx *context.Context) {
	ctx.Data["Title"] = ctx.Tr("settings.adopt")
	ctx.Data["PageIsSettingsRepos"] = true
	allowAdopt := ctx.IsUserSiteAdmin() || setting.Repository.AllowAdoptionOfUnadoptedRepositories
	ctx.Data["allowAdopt"] = allowAdopt
	allowDelete := ctx.IsUserSiteAdmin() || setting.Repository.AllowDeleteOfUnadoptedRepositories
	ctx.Data["allowDelete"] = allowDelete

	dir := ctx.FormString("id")
	action := ctx.FormString("action")

	ctxUser := ctx.Doer
	op := webop.StartWebOp(ctx, "web_unadopted_repo_action",
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin),
		attribute.String("unadopted_action_requested", action),
		attribute.String("repo_name_requested", dir),
		attribute.Bool("adoption_allowed_setting", setting.Repository.AllowAdoptionOfUnadoptedRepositories),
		attribute.Bool("unadopted_delete_allowed_setting", setting.Repository.AllowDeleteOfUnadoptedRepositories),
	)
	defer op.End()

	// check not a repo
	has, err := repo_model.IsRepositoryModelExist(ctx, ctxUser, dir)
	if err != nil {
		op.Fail(err)
		ctx.ServerError("IsRepositoryExist", err)
		return
	}

	exist, err := git.IsRepositoryExist(ctx, gitrepo.CodeRepoByName(ctxUser.Name, dir))
	if err != nil {
		op.Fail(err)
		ctx.ServerError("IsDir", err)
		return
	}
	op.SetWebAttrs(attribute.Bool("repo_model_exists", has), attribute.Bool("git_repo_exists", exist))
	if has || !exist {
		op.Outcome("skipped_not_unadopted") // Fallthrough to failure mode
	} else if action == "adopt" && allowAdopt {
		if _, err := repo_service.AdoptRepository(ctx, ctxUser, ctxUser, repo_service.CreateRepoOptions{
			Name:      dir,
			IsPrivate: true,
		}); err != nil {
			op.Fail(err)
			ctx.ServerError("repository.AdoptRepository", err)
			return
		}
		op.Outcome("adopted")
		ctx.Flash.Success(ctx.Tr("repo.adopt_preexisting_success", dir))
	} else if action == "delete" && allowDelete {
		if err := repo_service.DeleteUnadoptedRepository(ctx, ctxUser, ctxUser, dir); err != nil {
			op.Fail(err)
			ctx.ServerError("repository.AdoptRepository", err)
			return
		}
		op.Outcome("deleted")
		ctx.Flash.Success(ctx.Tr("repo.delete_preexisting_success", dir))
	} else {
		op.Outcome("refused_not_allowed")
	}

	ctx.Redirect(setting.AppSubURL + "/user/settings/repos")
}
