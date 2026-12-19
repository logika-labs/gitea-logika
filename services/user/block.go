// Copyright 2024 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package user

import (
	"context"

	"gitea.dev/models/db"
	issues_model "gitea.dev/models/issues"
	org_model "gitea.dev/models/organization"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	repo_service "gitea.dev/services/repository"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

func CanBlockUser(ctx context.Context, doer, blocker, blockee *user_model.User) bool {
	if blocker.ID == blockee.ID {
		return false
	}
	if doer.ID == blockee.ID {
		return false
	}

	if blockee.IsOrganization() {
		return false
	}

	if user_model.IsUserBlockedBy(ctx, blockee, blocker.ID) {
		return false
	}

	if blocker.IsOrganization() {
		org := org_model.OrgFromUser(blocker)
		if isMember, _ := org.IsOrgMember(ctx, blockee.ID); isMember {
			return false
		}
		if isAdmin, _ := org.IsOwnedBy(ctx, doer.ID); !isAdmin && !doer.IsAdmin {
			return false
		}
	} else if !doer.IsAdmin && doer.ID != blocker.ID {
		return false
	}

	return true
}

func CanUnblockUser(ctx context.Context, doer, blocker, blockee *user_model.User) bool {
	if doer.ID == blockee.ID {
		return false
	}

	if !user_model.HasBlocking(ctx, blockee.ID, blocker.ID) {
		return false
	}

	if blocker.IsOrganization() {
		org := org_model.OrgFromUser(blocker)
		if isAdmin, _ := org.IsOwnedBy(ctx, doer.ID); !isAdmin && !doer.IsAdmin {
			return false
		}
	} else if !doer.IsAdmin && doer.ID != blocker.ID {
		return false
	}

	return true
}

func BlockUser(ctx context.Context, doer, blocker, blockee *user_model.User, note string) (err error) {
	ctx, span := startBlockSpan(ctx, "user_block", doer, blocker, blockee)
	outcome := "failed"
	defer func() { endBlockSpan(ctx, span, outcome, err, blocker, blockee) }()
	if blockee.IsOrganization() {
		outcome = "refused_org_blockee"
		return user_model.ErrBlockOrganization
	}

	if !CanBlockUser(ctx, doer, blocker, blockee) {
		outcome = "refused_cannot_block"
		return user_model.ErrCanNotBlock
	}

	err = db.WithTx(ctx, func(ctx context.Context) error {
		// unfollow each other
		if err := user_model.UnfollowUser(ctx, blocker.ID, blockee.ID); err != nil {
			return err
		}
		if err := user_model.UnfollowUser(ctx, blockee.ID, blocker.ID); err != nil {
			return err
		}

		// unstar each other
		if err := unstarRepos(ctx, blocker, blockee); err != nil {
			return err
		}
		if err := unstarRepos(ctx, blockee, blocker); err != nil {
			return err
		}

		// unwatch each others repositories
		if err := unwatchRepos(ctx, blocker, blockee); err != nil {
			return err
		}
		if err := unwatchRepos(ctx, blockee, blocker); err != nil {
			return err
		}

		// unassign each other from issues
		if err := unassignIssues(ctx, blocker, blockee); err != nil {
			return err
		}
		if err := unassignIssues(ctx, blockee, blocker); err != nil {
			return err
		}

		// remove each other from repository collaborations
		if err := removeCollaborations(ctx, blocker, blockee); err != nil {
			return err
		}
		if err := removeCollaborations(ctx, blockee, blocker); err != nil {
			return err
		}

		// cancel each other repository transfers
		if err := cancelRepositoryTransfers(ctx, doer, blocker, blockee); err != nil {
			return err
		}
		if err := cancelRepositoryTransfers(ctx, doer, blockee, blocker); err != nil {
			return err
		}

		return db.Insert(ctx, &user_model.Blocking{
			BlockerID: blocker.ID,
			BlockeeID: blockee.ID,
			Note:      note,
		})
	})
	if err == nil {
		outcome = "blocked"
	}
	return err
}

// startBlockSpan logs who blocks whom and the authority CanBlockUser and CanUnblockUser read.
func startBlockSpan(ctx context.Context, name string, doer, blocker, blockee *user_model.User) (context.Context, trace.Span) {
	attrs := []attribute.KeyValue{
		attribute.Int64("actor_id", doer.ID),
		attribute.Bool("actor_is_admin", doer.IsAdmin),
		attribute.Int64("blocker_id", blocker.ID),
		attribute.Int64("blockee_id", blockee.ID),
		attribute.Bool("blocker_is_org", blocker.IsOrganization()),
		attribute.Bool("blockee_is_org", blockee.IsOrganization()),
		attribute.Bool("block_exists_before", user_model.HasBlocking(ctx, blockee.ID, blocker.ID)),
	}
	if blocker.IsOrganization() {
		org := org_model.OrgFromUser(blocker)
		isOwner, _ := org.IsOwnedBy(ctx, doer.ID)
		isMember, _ := org.IsOrgMember(ctx, blockee.ID)
		attrs = append(attrs, attribute.Bool("actor_is_org_owner", isOwner), attribute.Bool("blockee_is_org_member", isMember))
	}
	switch name {
	case "user_block":
		return tracer.Start(ctx, "user_block", trace.WithAttributes(attrs...))
	default:
		return tracer.Start(ctx, "user_unblock", trace.WithAttributes(attrs...))
	}
}

func endBlockSpan(ctx context.Context, span trace.Span, outcome string, err error, blocker, blockee *user_model.User) {
	if outcome == "blocked" || outcome == "unblocked" {
		follows, _ := db.GetEngine(ctx).Where("(user_id = ? AND follow_id = ?) OR (user_id = ? AND follow_id = ?)", blocker.ID, blockee.ID, blockee.ID, blocker.ID).Count(new(user_model.Follow))
		collaborations, _ := db.GetEngine(ctx).Table("collaboration").Join("INNER", "repository", "repository.id = collaboration.repo_id").
			Where("(repository.owner_id = ? AND collaboration.user_id = ?) OR (repository.owner_id = ? AND collaboration.user_id = ?)", blocker.ID, blockee.ID, blockee.ID, blocker.ID).
			Count()
		span.SetAttributes(
			attribute.Bool("block_exists_after", user_model.HasBlocking(ctx, blockee.ID, blocker.ID)),
			attribute.Int64("follows_left", follows),
			attribute.Int64("block_collaborations_left", collaborations),
		)
	}
	span.SetAttributes(attribute.String("outcome", outcome))
	if outcome != "failed" {
		err = nil
	}
	endSpan(span, err)
}

func unstarRepos(ctx context.Context, starrer, repoOwner *user_model.User) error {
	opts := &repo_model.StarredReposOptions{
		ListOptions: db.ListOptions{
			Page:     1,
			PageSize: 25,
		},
		StarrerID:   starrer.ID,
		RepoOwnerID: repoOwner.ID,
	}

	for {
		repos, err := repo_model.GetStarredRepos(ctx, opts)
		if err != nil {
			return err
		}

		if len(repos) == 0 {
			return nil
		}

		for _, repo := range repos {
			if err := repo_model.StarRepo(ctx, starrer, repo, false); err != nil {
				return err
			}
		}

		opts.Page++
	}
}

func unwatchRepos(ctx context.Context, watcher, repoOwner *user_model.User) error {
	opts := &repo_model.WatchedReposOptions{
		ListOptions: db.ListOptions{
			Page:     1,
			PageSize: 25,
		},
		WatcherID:   watcher.ID,
		RepoOwnerID: repoOwner.ID,
	}

	for {
		repos, _, err := repo_model.GetWatchedRepos(ctx, opts)
		if err != nil {
			return err
		}

		if len(repos) == 0 {
			return nil
		}

		for _, repo := range repos {
			if err := repo_model.WatchRepoAuto(ctx, watcher, repo, false); err != nil {
				return err
			}
		}

		opts.Page++
	}
}

func cancelRepositoryTransfers(ctx context.Context, doer, sender, recipient *user_model.User) error {
	transfers, err := repo_model.GetPendingRepositoryTransfers(ctx, &repo_model.PendingRepositoryTransferOptions{
		SenderID:    sender.ID,
		RecipientID: recipient.ID,
	})
	if err != nil {
		return err
	}

	for _, transfer := range transfers {
		if err := repo_service.CancelRepositoryTransfer(ctx, transfer, doer); err != nil {
			return err
		}
	}

	return nil
}

func unassignIssues(ctx context.Context, assignee, repoOwner *user_model.User) error {
	opts := &issues_model.AssignedIssuesOptions{
		ListOptions: db.ListOptions{
			Page:     1,
			PageSize: 25,
		},
		AssigneeID:  assignee.ID,
		RepoOwnerID: repoOwner.ID,
	}

	for {
		issues, _, err := issues_model.GetAssignedIssues(ctx, opts)
		if err != nil {
			return err
		}

		if len(issues) == 0 {
			return nil
		}

		for _, issue := range issues {
			if err := issue.LoadAssignees(ctx); err != nil {
				return err
			}

			if _, _, err := issues_model.ToggleIssueAssignee(ctx, issue, assignee, assignee.ID); err != nil {
				return err
			}
		}

		opts.Page++
	}
}

func removeCollaborations(ctx context.Context, repoOwner, collaborator *user_model.User) error {
	opts := &repo_model.FindCollaborationOptions{
		ListOptions: db.ListOptions{
			Page:     1,
			PageSize: 25,
		},
		CollaboratorID: collaborator.ID,
		RepoOwnerID:    repoOwner.ID,
	}

	for {
		collaborations, _, err := repo_model.GetCollaborators(ctx, opts)
		if err != nil {
			return err
		}

		if len(collaborations) == 0 {
			return nil
		}

		for _, collaboration := range collaborations {
			repo, err := repo_model.GetRepositoryByID(ctx, collaboration.Collaboration.RepoID)
			if err != nil {
				return err
			}

			if err := repo_service.DeleteCollaboration(ctx, repo, collaborator); err != nil {
				return err
			}
		}

		opts.Page++
	}
}

func UnblockUser(ctx context.Context, doer, blocker, blockee *user_model.User) (err error) {
	ctx, span := startBlockSpan(ctx, "user_unblock", doer, blocker, blockee)
	outcome := "failed"
	defer func() { endBlockSpan(ctx, span, outcome, err, blocker, blockee) }()
	if blockee.IsOrganization() {
		outcome = "refused_org_blockee"
		return user_model.ErrBlockOrganization
	}

	if !CanUnblockUser(ctx, doer, blocker, blockee) {
		outcome = "refused_cannot_unblock"
		return user_model.ErrCanNotUnblock
	}

	err = db.WithTx(ctx, func(ctx context.Context) error {
		block, err := user_model.GetBlocking(ctx, blocker.ID, blockee.ID)
		if err != nil {
			return err
		}
		if block != nil {
			_, err = db.DeleteByID[user_model.Blocking](ctx, block.ID)
			return err
		}
		return nil
	})
	if err == nil {
		outcome = "unblocked"
	}
	return err
}
