// Copyright 2020 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package stats

import (
	"context"
	"fmt"

	repo_model "gitea.dev/models/repo"
	"gitea.dev/modules/git"
	"gitea.dev/modules/git/languagestats"
	"gitea.dev/modules/globallock"
	"gitea.dev/modules/log"
	"gitea.dev/modules/process"
	"gitea.dev/modules/setting"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// DBIndexer implements Indexer interface to use database's like search
type DBIndexer struct{}

// Index repository status function
func (db *DBIndexer) Index(ctx context.Context, id int64) (err error) {
	outcome := "failed"
	ctx, span := tracer.Start(ctx, "repo_stats_update.repo", trace.WithAttributes(attribute.Int64("repo_id", id)))
	defer func() {
		if err != nil {
			outcome = "failed"
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.SetAttributes(attribute.String("outcome", outcome))
		span.End()
	}()

	ctx, _, finished := process.GetManager().AddContext(ctx, fmt.Sprintf("Stats.DB Index Repo[%d]", id))
	defer finished()

	// the unique queue doesn't stop two workers from indexing the same repository at once
	releaser, err := globallock.Lock(ctx, fmt.Sprintf("repo_stats_index_%d", id))
	if err != nil {
		return err
	}
	defer releaser()

	repo, err := repo_model.GetRepositoryByID(ctx, id)
	if err != nil {
		return err
	}
	span.SetAttributes(attribute.Bool("repo_is_empty", repo.IsEmpty))
	if repo.IsEmpty {
		outcome = "skipped_empty"
		return nil
	}

	status, err := repo_model.GetIndexerStatus(ctx, repo, repo_model.RepoIndexerTypeStats)
	if err != nil {
		return err
	}
	span.SetAttributes(attribute.String("index_commit_before", status.CommitSha))

	gitRepo, err := git.OpenRepository(ctx, repo)
	if err != nil {
		if err.Error() == "no such file or directory" {
			outcome = "skipped_no_git_repo"
			return nil
		}
		return err
	}
	defer gitRepo.Close()

	// Get latest commit for default branch
	commitID, err := gitRepo.GetBranchCommitID(ctx, repo.DefaultBranch)
	if err != nil {
		if git.IsErrBranchNotExist(err) || git.IsErrNotExist(err) || setting.IsInTesting {
			log.Debug("Unable to get commit ID for default branch %s in %s ... skipping this repository", repo.DefaultBranch, repo.FullName())
			outcome = "skipped_no_default_branch"
			return nil
		}
		log.Error("Unable to get commit ID for default branch %s in %s. Error: %v", repo.DefaultBranch, repo.FullName(), err)
		return err
	}
	span.SetAttributes(attribute.String("index_commit_after", commitID))

	// Do not recalculate stats if already calculated for this commit
	if status.CommitSha == commitID {
		outcome = "skipped_up_to_date"
		return nil
	}

	// Calculate and save language statistics to database
	stats, err := languagestats.GetLanguageStats(ctx, gitRepo, commitID)
	if err != nil {
		if !setting.IsInTesting {
			log.Error("Unable to get language stats for ID %s for default branch %s in %s. Error: %v", commitID, repo.DefaultBranch, repo.FullName(), err)
		}
		return err
	}
	err = repo_model.UpdateLanguageStats(ctx, repo, commitID, stats)
	if err != nil {
		log.Error("Unable to update language stats for ID %s for default branch %s in %s. Error: %v", commitID, repo.DefaultBranch, repo.FullName(), err)
		return err
	}

	log.Debug("DBIndexer completed language stats for ID %s for default branch %s in %s. stats count: %d", commitID, repo.DefaultBranch, repo.FullName(), len(stats))
	outcome = "updated"
	return nil
}

// Close dummy function
func (db *DBIndexer) Close() {
}
