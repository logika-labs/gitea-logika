// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package setting

import (
	"net/http"

	"gitea.dev/modules/git"
	"gitea.dev/modules/setting"
	"gitea.dev/routers/web/repo"
	"gitea.dev/routers/web/repo/repotrace"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
)

// GitHooks hooks of a repository
func GitHooks(ctx *context.Context) {
	span := repotrace.StartPageView(ctx, "settings_git_hooks")
	defer span.End()

	ctx.Data["Title"] = ctx.Tr("repo.settings.githooks")
	ctx.Data["PageIsSettingsGitHooks"] = true

	hooks, err := git.ListHooks(ctx.Repo.GitRepo)
	if err != nil {
		ctx.ServerError("Hooks", err)
		return
	}
	ctx.Data["Hooks"] = hooks

	ctx.HTML(http.StatusOK, tplGithooks)
}

// GitHooksEdit render for editing a hook of repository page
func GitHooksEdit(ctx *context.Context) {
	span := repotrace.StartPageView(ctx, "settings_git_hook_edit")
	defer span.End()

	ctx.Data["Title"] = ctx.Tr("repo.settings.githooks")
	ctx.Data["PageIsSettingsGitHooks"] = true

	name := ctx.PathParam("name")
	hook, err := git.GetHook(ctx.Repo.GitRepo, name)
	if err != nil {
		if err == git.ErrNotValidHook {
			ctx.NotFound(err)
		} else {
			ctx.ServerError("GetHook", err)
		}
		return
	}
	ctx.Data["Hook"] = hook
	ctx.Data["CodeEditorConfig"] = repo.CodeEditorConfig{Filename: name + ".sh", IndentStyle: "tab", TabWidth: 4}
	ctx.HTML(http.StatusOK, tplGithookEdit)
}

// GitHooksEditPost response for editing a git hook of a repository
func GitHooksEditPost(ctx *context.Context) {
	span := repotrace.StartSettingWrite(ctx, "git_hook_edit",
		attribute.Bool("git_hooks_disabled", setting.DisableGitHooks),
		attribute.Bool("actor_allow_git_hook", ctx.Doer.AllowGitHook),
	)
	defer span.End()

	name := ctx.PathParam("name")
	span.Span.SetAttributes(attribute.String("git_hook_name", name))
	hook, err := git.GetHook(ctx.Repo.GitRepo, name)
	if err != nil {
		if err == git.ErrNotValidHook {
			span.Refuse("unknown_hook")
			ctx.NotFound(err)
		} else {
			ctx.ServerError("GetHook", err)
		}
		return
	}
	hook.Content = ctx.FormString("content")
	span.Span.SetAttributes(attribute.Int("git_hook_content_length", len(hook.Content)))
	if err = hook.Update(); err != nil {
		ctx.ServerError("hook.Update", err)
		return
	}
	if stored, err := git.GetHook(ctx.Repo.GitRepo, name); err != nil {
		span.Fail(err)
	} else {
		span.Span.SetAttributes(attribute.Int("git_hook_content_length_after", len(stored.Content)))
	}
	ctx.Redirect(ctx.Repo.RepoLink + "/settings/hooks/git")
}
