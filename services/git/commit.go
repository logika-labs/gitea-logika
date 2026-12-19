// Copyright 2025 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package git

import (
	"context"

	asymkey_model "gitea.dev/models/asymkey"
	git_model "gitea.dev/models/git"
	"gitea.dev/models/gituser"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/container"
	"gitea.dev/modules/git"
	asymkey_service "gitea.dev/services/asymkey"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// ParseCommitsWithSignature checks if signaute of commits are corresponding to users gpg keys.
func ParseCommitsWithSignature(ctx context.Context, repo *repo_model.Repository, oldCommits []*gituser.UserCommit, repoTrustModel repo_model.TrustModelType) (_ []*asymkey_model.SignCommit, err error) {
	ctx, span := tracer.Start(ctx, "git_commit_signatures_check", trace.WithAttributes(
		attribute.Int64("repo_id", repo.ID),
		attribute.String("repo_trust_model", repoTrustModel.String()),
		attribute.Int("commits_checked", len(oldCommits)),
	))
	var verified, trusted, trustedOtherSigner, usersFound int
	defer func() {
		outcome := "done"
		if err != nil {
			outcome = "failed"
			failSpan(span, err)
		}
		span.SetAttributes(
			attribute.String("outcome", outcome),
			attribute.Int("committer_users_found", usersFound),
			attribute.Int("commits_verified", verified),
			attribute.Int("commits_trusted", trusted),
			attribute.Int("commits_trusted_signer_not_committer", trustedOtherSigner),
		)
		span.End()
	}()
	newCommits := make([]*asymkey_model.SignCommit, 0, len(oldCommits))
	keyMap := map[string]bool{}

	emails := make(container.Set[string])
	for _, c := range oldCommits {
		if c.GitCommit.Committer != nil {
			emails.Add(c.GitCommit.Committer.Email)
		}
	}

	span.SetAttributes(attribute.Int("committer_emails", len(emails)))
	emailUsers, err := user_model.GetUsersByEmails(ctx, emails.Values())
	if err != nil {
		return nil, err
	}
	for email := range emails {
		if emailUsers.GetByEmail(email) != nil {
			usersFound++
		}
	}

	for _, c := range oldCommits {
		committerUser := emailUsers.GetByEmail(c.GitCommit.Committer.Email) // FIXME: why GetUserCommitsByGitCommits uses "Author", but ParseCommitsWithSignature uses "Committer"?
		signCommit := &asymkey_model.SignCommit{
			UserCommit:   c,
			Verification: asymkey_service.ParseCommitWithSignatureCommitter(ctx, c.GitCommit, committerUser),
		}

		isOwnerMemberCollaborator := func(user *user_model.User) (bool, error) {
			return repo_model.HasAccessToRepoCodeUnit(ctx, repo, user.ID)
		}

		if err := asymkey_model.CalculateTrustStatus(signCommit.Verification, repoTrustModel, isOwnerMemberCollaborator, &keyMap); err != nil {
			failSpan(span, err)
		}
		if v := signCommit.Verification; v != nil && v.Verified {
			verified++
			if v.TrustStatus == "trusted" {
				trusted++
				if v.SigningUser != nil && v.SigningUser.ID != 0 && (v.CommittingUser == nil || v.CommittingUser.ID != v.SigningUser.ID) {
					trustedOtherSigner++
				}
			}
		}

		newCommits = append(newCommits, signCommit)
	}
	return newCommits, nil
}

// ConvertFromGitCommit converts git commits into SignCommitWithStatuses
func ConvertFromGitCommit(ctx context.Context, commits []*git.Commit, repo *repo_model.Repository, currentRef git.RefName) ([]*git_model.SignCommitWithStatuses, error) {
	userCommits, err := gituser.GetUserCommitsByGitCommits(ctx, commits, repo.Link(), currentRef)
	if err != nil {
		return nil, err
	}
	signedCommits, err := ParseCommitsWithSignature(
		ctx,
		repo,
		userCommits,
		repo.GetTrustModel(),
	)
	if err != nil {
		return nil, err
	}
	return ParseCommitsWithStatus(ctx, signedCommits, repo)
}

// ParseCommitsWithStatus checks commits latest statuses and calculates its worst status state
func ParseCommitsWithStatus(ctx context.Context, oldCommits []*asymkey_model.SignCommit, repo *repo_model.Repository) (_ []*git_model.SignCommitWithStatuses, err error) {
	if len(oldCommits) == 0 {
		return nil, nil
	}
	ctx, span := tracer.Start(ctx, "git_commit_statuses_load", trace.WithAttributes(
		attribute.Int64("repo_id", repo.ID),
		attribute.Int("commits_requested", len(oldCommits)),
	))
	defer func() {
		outcome := "done"
		if err != nil {
			outcome = "failed"
			failSpan(span, err)
		}
		span.SetAttributes(attribute.String("outcome", outcome))
		span.End()
	}()

	commitIDs := make([]string, 0, len(oldCommits))
	for _, c := range oldCommits {
		commitIDs = append(commitIDs, c.GitCommit.ID.String())
	}
	statusMap, err := git_model.GetLatestCommitStatusForRepoCommitIDs(ctx, repo.ID, commitIDs)
	if err != nil {
		return nil, err
	}
	requested := container.SetOf(commitIDs...)
	var found, otherRepo, otherCommit int
	for sha, statuses := range statusMap {
		for _, s := range statuses {
			found++
			if s.RepoID != repo.ID {
				otherRepo++
			}
			if s.SHA != sha || !requested.Contains(s.SHA) {
				otherCommit++
			}
		}
	}
	span.SetAttributes(
		attribute.Int("status_commits_found", len(statusMap)),
		attribute.Int("statuses_found", found),
		attribute.Int("statuses_other_repo", otherRepo),
		attribute.Int("statuses_other_commit", otherCommit),
	)

	newCommits := make([]*git_model.SignCommitWithStatuses, 0, len(oldCommits))
	for _, c := range oldCommits {
		statuses := statusMap[c.GitCommit.ID.String()]
		newCommits = append(newCommits, &git_model.SignCommitWithStatuses{
			SignCommit: c,
			Statuses:   statuses,
			Status:     git_model.CalcCommitStatus(statuses),
		})
	}
	return newCommits, nil
}
