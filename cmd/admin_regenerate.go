// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"gitea.dev/models/db"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/modules/git/gitrepo"
	"gitea.dev/modules/graceful"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/util"
	asymkey_service "gitea.dev/services/asymkey"
	repo_service "gitea.dev/services/repository"

	"github.com/urfave/cli/v3"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"xorm.io/builder"
)

func newRegenerateHooksCommand() *cli.Command {
	return &cli.Command{
		Name:   "hooks",
		Usage:  "Regenerate git-hooks",
		Action: runRegenerateHooks,
	}
}

func newRegenerateKeysCommand() *cli.Command {
	return &cli.Command{
		Name:   "keys",
		Usage:  "Regenerate authorized_keys file",
		Action: withCommandSpan(runRegenerateKeys),
	}
}

func runRegenerateHooks(ctx context.Context, _ *cli.Command) (err error) {
	ctx, span := tracer.Start(ctx, "admin_regenerate_hooks")
	defer func() { endSpan(span, "", err) }()
	if err = initDB(ctx); err != nil {
		return err
	}
	reposInDB, err := db.GetEngine(ctx).Count(new(repo_model.Repository))
	if err != nil {
		return err
	}
	span.SetAttributes(attribute.Int64("repos_in_db", reposInDB))
	if err = repo_service.SyncRepositoryHooks(graceful.GetManager().ShutdownContext()); err != nil {
		return err
	}
	span.SetAttributes(attribute.Int64("repos_hooks_current_after", countReposWithCurrentHooks(ctx, span)))
	return nil
}

// countReposWithCurrentHooks reads each repository's pre-receive hook back from disk: it must call this binary with this config
func countReposWithCurrentHooks(ctx context.Context, span trace.Span) (n int64) {
	want := util.ShellEscape(setting.AppPath) + " hook --config=" + util.ShellEscape(setting.CustomConf) + " pre-receive"
	err := db.Iterate(ctx, builder.Gt{"id": 0}, func(ctx context.Context, repo *repo_model.Repository) error {
		content, err := os.ReadFile(filepath.Join(gitrepo.RepoLocalPath(repo), "hooks", "pre-receive.d", "gitea"))
		if err == nil && strings.Contains(string(content), want) {
			n++
		}
		return nil
	})
	if err != nil {
		span.RecordError(err)
	}
	return n
}

func runRegenerateKeys(ctx context.Context, _ *cli.Command) error {
	if err := initDB(ctx); err != nil {
		return err
	}
	return asymkey_service.RewriteAllPublicKeys(ctx)
}
