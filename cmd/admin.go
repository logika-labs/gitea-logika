// Copyright 2016 The Gogs Authors. All rights reserved.
// Copyright 2016 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"context"
	"fmt"

	"gitea.dev/models/db"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/modules/git"
	"gitea.dev/modules/log"
	repo_module "gitea.dev/modules/repository"

	"github.com/urfave/cli/v3"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

func newAdminCommand() *cli.Command {
	return &cli.Command{
		Name:  "admin",
		Usage: "Perform common administrative operations",
		Commands: []*cli.Command{
			newUserCommand(),
			newRepoSyncReleasesCommand(),
			newRegenerateCommand(),
			newAuthCommand(),
			newSendMailCommand(),
		},
	}
}

func newRepoSyncReleasesCommand() *cli.Command {
	return &cli.Command{
		Name:   "repo-sync-releases",
		Usage:  "Synchronize repository releases with tags",
		Action: runRepoSyncReleases,
	}
}

func newRegenerateCommand() *cli.Command {
	return &cli.Command{
		Name:  "regenerate",
		Usage: "Regenerate specific files",
		Commands: []*cli.Command{
			newRegenerateHooksCommand(),
			newRegenerateKeysCommand(),
		},
	}
}

func newAuthCommand() *cli.Command {
	return &cli.Command{
		Name:  "auth",
		Usage: "Modify external auth providers",
		Before: func(ctx context.Context, _ *cli.Command) (context.Context, error) {
			return cliAuditContext(ctx), nil
		},
		Commands: []*cli.Command{
			microcmdAuthAddOauth(),
			microcmdAuthUpdateOauth(),
			microcmdAuthAddLdapBindDn(),
			microcmdAuthUpdateLdapBindDn(),
			microcmdAuthAddLdapSimpleAuth(),
			microcmdAuthUpdateLdapSimpleAuth(),
			microcmdAuthAddSMTP(),
			microcmdAuthUpdateSMTP(),
			newAuthListCommand(),
			newAuthDeleteCommand(),
		},
	}
}

func newSendMailCommand() *cli.Command {
	return &cli.Command{
		Name:   "sendmail",
		Usage:  "Send a message to all users",
		Action: runSendMail,
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:     "title",
				Usage:    "a title of a message",
				Required: true,
			},
			&cli.StringFlag{
				Name:  "content",
				Usage: "a content of a message",
				Value: "",
			},
			&cli.BoolFlag{
				Name:    "force",
				Aliases: []string{"f"},
				Usage:   "A flag to bypass a confirmation step",
			},
		},
	}
}

func idFlag() *cli.Int64Flag {
	return &cli.Int64Flag{
		Name:  "id",
		Usage: "ID of authentication source",
	}
}

func runRepoSyncReleases(ctx context.Context, _ *cli.Command) (err error) {
	ctx, span := tracer.Start(ctx, "admin_repo_sync_releases")
	var outcome string
	var seen, synced, failed int64
	defer func() {
		span.SetAttributes(
			attribute.Int64("repos_seen", seen),
			attribute.Int64("repos_synced", synced),
			attribute.Int64("repos_failed", failed),
		)
		endSpan(span, outcome, err)
	}()
	if err := initDB(ctx); err != nil {
		return err
	}

	if err := git.InitSimple(); err != nil {
		return err
	}

	reposInDB, err := db.GetEngine(ctx).Count(&repo_model.Repository{})
	if err != nil {
		return err
	}
	span.SetAttributes(attribute.Int64("repos_in_db", reposInDB))

	log.Trace("Synchronizing repository releases (this may take a while)")
	for page := 1; ; page++ {
		span.SetAttributes(attribute.Int64("repos_search_pages", int64(page)))
		repos, count, err := repo_model.SearchRepositoryByName(ctx, repo_model.SearchRepoOptions{
			ListOptions: db.ListOptions{
				PageSize: repo_model.RepositoryListDefaultPageSize,
				Page:     page,
			},
			Private: true,
		})
		if err != nil {
			return fmt.Errorf("SearchRepositoryByName: %w", err)
		}
		if len(repos) == 0 {
			break
		}
		log.Trace("Processing next %d repos of %d", len(repos), count)
		for _, repo := range repos {
			seen++
			log.Trace("Synchronizing repo %s", repo.FullName())
			gitRepo, err := git.OpenRepository(ctx, repo)
			if err != nil {
				log.Warn("OpenRepository: %v", err)
				failed++
				span.RecordError(err, trace.WithAttributes(attribute.Int64("repo_id", repo.ID)))
				continue
			}

			oldnum, err := getReleaseCount(ctx, repo.ID)
			if err != nil {
				log.Warn(" GetReleaseCountByRepoID: %v", err)
			}
			log.Trace(" currentNumReleases is %d, running SyncReleasesWithTags", oldnum)

			if _, err = repo_module.SyncReleasesWithTags(ctx, repo, gitRepo); err != nil {
				log.Warn(" SyncReleasesWithTags: %v", err)
				failed++
				span.RecordError(err, trace.WithAttributes(attribute.Int64("repo_id", repo.ID)))
				gitRepo.Close()
				continue
			}

			count, err = getReleaseCount(ctx, repo.ID)
			if err != nil {
				log.Warn(" GetReleaseCountByRepoID: %v", err)
				failed++
				span.RecordError(err, trace.WithAttributes(attribute.Int64("repo_id", repo.ID)))
				gitRepo.Close()
				continue
			}
			synced++

			log.Trace("repo %s releases synchronized to tags: from %d to %d",
				repo.FullName(), oldnum, count)
			gitRepo.Close()
		}
	}

	if failed > 0 {
		outcome = "partial"
		span.SetStatus(codes.Error, fmt.Sprintf("%d of %d repositories failed to synchronize their releases", failed, seen))
	}
	return nil
}

func getReleaseCount(ctx context.Context, id int64) (int64, error) {
	return db.Count[repo_model.Release](
		ctx,
		repo_model.FindReleasesOptions{
			RepoID:      id,
			IncludeTags: true,
		},
	)
}
