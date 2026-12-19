// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package issue

import (
	"context"
	"errors"
	"fmt"

	activities_model "gitea.dev/models/activities"
	"gitea.dev/models/db"
	issues_model "gitea.dev/models/issues"
	"gitea.dev/models/perm"
	access_model "gitea.dev/models/perm/access"
	project_model "gitea.dev/models/project"
	repo_model "gitea.dev/models/repo"
	system_model "gitea.dev/models/system"
	"gitea.dev/models/unit"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/git"
	"gitea.dev/modules/log"
	"gitea.dev/modules/storage"
	"gitea.dev/modules/util"
	notify_service "gitea.dev/services/notify"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// NewIssue creates new issue with labels for repository.
func NewIssue(ctx context.Context, repo *repo_model.Repository, issue *issues_model.Issue, labelIDs []int64, uuids []string, assigneeIDs, projectIDs []int64) (err error) {
	ctx, span := tracer.Start(ctx, "issue_create", trace.WithAttributes(
		attribute.Int64("repo_id", repo.ID),
		attribute.Int64("actor_id", issue.PosterID),
		attribute.Bool("is_pull", issue.IsPull),
		attribute.Int("labels_requested", len(labelIDs)),
		attribute.Int("attachments_requested", len(uuids)),
		attribute.Int("assignees_requested", len(assigneeIDs)),
		attribute.Int("projects_requested", len(projectIDs)),
		attribute.Int64("milestone_id", issue.MilestoneID),
	))
	outcome := "failed"
	assigneesMissing := 0
	defer func() {
		if err == nil {
			outcome = "done"
			span.SetAttributes(
				attribute.Int64("issue_id", issue.ID),
				attribute.Int64("issue_index", issue.Index),
				attribute.Int64("labels_after", countRows(ctx, "issue_label", "issue_id = ?", issue.ID)),
				attribute.Int64("assignees_after", countRows(ctx, "issue_assignees", "issue_id = ?", issue.ID)),
				attribute.Int64("attachments_after", countRows(ctx, "attachment", "issue_id = ?", issue.ID)),
				attribute.Int64("repo_num_issues_after", readInt(ctx, "repository", "num_issues", repo.ID)),
				attribute.Int64("repo_issues_counted_after", countRows(ctx, "issue", "repo_id = ? AND is_pull = ?", repo.ID, false)),
			)
		} else if outcome == "failed" && (errors.Is(err, util.ErrNotExist) || errors.Is(err, util.ErrPermissionDenied) || errors.Is(err, util.ErrInvalidArgument)) {
			outcome = "refused_invalid_input" // e.g. a project id that doesn't exist or isn't reachable: answered 4xx
		} else if outcome == "failed" {
			failSpan(span, err)
		}
		span.SetAttributes(attribute.String("outcome", outcome), attribute.Int("assignees_missing", assigneesMissing))
		span.End()
	}()
	if err := issue.LoadPoster(ctx); err != nil {
		return err
	}

	if user_model.IsUserBlockedBy(ctx, issue.Poster, repo.OwnerID) || user_model.IsUserBlockedBy(ctx, issue.Poster, assigneeIDs...) {
		outcome = "refused_blocked"
		return user_model.ErrBlockedUser
	}

	assigneeCommentMap := make(map[int64]*issues_model.Comment)
	assignees := make(map[int64]*user_model.User)
	if err := db.WithTx(ctx, func(ctx context.Context) error {
		if err := issues_model.NewIssue(ctx, repo, issue, labelIDs, uuids); err != nil {
			return err
		}
		for _, assigneeID := range assigneeIDs {
			assignee, err := user_model.GetUserByID(ctx, assigneeID)
			if err != nil {
				log.Error("GetUserByID: %v", err)
				if !user_model.IsErrUserNotExist(err) {
					failSpan(span, err)
				}
				assigneesMissing++
				continue
			}
			assignees[assigneeID] = assignee
			comment, err := AddAssigneeIfNotAssigned(ctx, issue, issue.Poster, assignee)
			if err != nil {
				return err
			}
			assigneeCommentMap[assigneeID] = comment
		}
		if len(projectIDs) > 0 {
			err := issues_model.IssueAssignOrRemoveProject(ctx, issue, issue.Poster, projectIDs)
			if err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}

	mentions, err := issues_model.FindAndUpdateIssueMentions(ctx, issue, issue.Poster, issue.Content)
	if err != nil {
		return err
	}

	notify_service.NewIssue(ctx, issue, mentions)
	if len(issue.Labels) > 0 {
		notify_service.IssueChangeLabels(ctx, issue.Poster, issue, issue.Labels, nil)
	}
	if issue.Milestone != nil {
		notify_service.IssueChangeMilestone(ctx, issue.Poster, issue, 0)
	}

	if len(assigneeIDs) > 0 {
		for _, assignee := range assignees {
			notify_service.IssueChangeAssignee(ctx, issue.Poster, issue, assignee, false, assigneeCommentMap[assignee.ID])
		}
	}

	return nil
}

// ChangeTitle changes the title of this issue, as the given user.
func ChangeTitle(ctx context.Context, issue *issues_model.Issue, doer *user_model.User, title string) (err error) {
	oldTitle := issue.Title
	ctx, span := tracer.Start(ctx, "issue_edit", trace.WithAttributes(
		attribute.String("issue_edit_field", "title"),
		attribute.Int64("issue_id", issue.ID),
		attribute.Int64("repo_id", issue.RepoID),
		attribute.Bool("is_pull", issue.IsPull),
		attribute.Bool("issue_title_unchanged", oldTitle == title),
		attribute.Bool("issue_title_wip_before", issues_model.HasWorkInProgressPrefix(oldTitle)),
		attribute.Bool("issue_title_wip_after", issues_model.HasWorkInProgressPrefix(title)),
	))
	codeOwnerReviewChecked := false
	outcome := ""
	defer func() {
		if outcome == "" {
			outcome = writeOutcome(span, err)
		}
		span.SetAttributes(attribute.String("outcome", outcome), attribute.Bool("code_owner_review_checked", codeOwnerReviewChecked))
		span.End()
	}()
	issue.Title = title

	if oldTitle == title {
		outcome = "skipped_unchanged"
		return nil
	}

	if err := issue.LoadRepo(ctx); err != nil {
		return err
	}
	span.SetAttributes(blockAttrs(ctx, doer, issue.PosterID, issue.Repo.OwnerID)...)

	if err := refusedIfBlocked(ctx, span, doer, issue.PosterID, issue.Repo); err != nil {
		return err
	}

	if err := issues_model.ChangeIssueTitle(ctx, issue, doer, oldTitle); err != nil {
		return err
	}

	var reviewNotifiers []*ReviewRequestNotifier
	if issue.IsPull && issues_model.HasWorkInProgressPrefix(oldTitle) && !issues_model.HasWorkInProgressPrefix(title) {
		if err := issue.LoadPullRequest(ctx); err != nil {
			return err
		}

		var err error
		codeOwnerReviewChecked = true
		reviewNotifiers, err = PullRequestCodeOwnersReview(ctx, issue.PullRequest)
		if err != nil {
			log.Error("PullRequestCodeOwnersReview: %v", err)
			failSpan(span, err)
		}
	}

	notify_service.IssueChangeTitle(ctx, doer, issue, oldTitle)
	ReviewRequestNotify(ctx, issue, issue.Poster, reviewNotifiers)

	return nil
}

// ChangeTimeEstimate changes the time estimate of this issue, as the given user.
func ChangeTimeEstimate(ctx context.Context, issue *issues_model.Issue, doer *user_model.User, timeEstimate int64) (err error) {
	issue.TimeEstimate = timeEstimate

	return issues_model.ChangeIssueTimeEstimate(ctx, issue, doer, timeEstimate)
}

// ChangeIssueRef changes the branch of this issue, as the given user.
func ChangeIssueRef(ctx context.Context, issue *issues_model.Issue, doer *user_model.User, ref string) error {
	oldRef := issue.Ref
	issue.Ref = ref

	if err := issues_model.ChangeIssueRef(ctx, issue, doer, oldRef); err != nil {
		return err
	}

	notify_service.IssueChangeRef(ctx, doer, issue, oldRef)

	return nil
}

// DeleteIssue deletes an issue
func DeleteIssue(ctx context.Context, doer *user_model.User, issue *issues_model.Issue) (err error) {
	ctx, span := tracer.Start(ctx, "issue_delete", trace.WithAttributes(
		attribute.Int64("issue_id", issue.ID),
		attribute.Int64("repo_id", issue.RepoID),
		attribute.Int64("actor_id", doer.ID),
		attribute.Bool("is_pull", issue.IsPull),
		attribute.Bool("issue_is_closed_before", issue.IsClosed),
		attribute.Int64("comments_before", countRows(ctx, "comment", "issue_id = ?", issue.ID)),
	))
	defer func() {
		if err != nil {
			failSpan(span, err)
		} else {
			span.SetAttributes(
				attribute.Int64("issue_rows_after", countRows(ctx, "issue", "id = ?", issue.ID)),
				attribute.Int64("comments_left", countRows(ctx, "comment", "issue_id = ?", issue.ID)),
				attribute.Int64("attachments_left", countRows(ctx, "attachment", "issue_id = ?", issue.ID)),
				attribute.Int64("pull_rows_left", countRows(ctx, "pull_request", "issue_id = ?", issue.ID)),
				attribute.Int64("repo_num_issues_after", readInt(ctx, "repository", util.Iif(issue.IsPull, "num_pulls", "num_issues"), issue.RepoID)),
				attribute.Int64("repo_issues_counted_after", countRows(ctx, "issue", "repo_id = ? AND is_pull = ?", issue.RepoID, issue.IsPull)),
			)
		}
		span.End()
	}()
	// load issue before deleting it
	if err := issue.LoadAttributes(ctx); err != nil {
		return err
	}
	if err := issue.LoadPullRequest(ctx); err != nil {
		return err
	}

	// delete entries in database
	attachmentPaths, err := deleteIssue(ctx, issue)
	if err != nil {
		return err
	}
	for _, attachmentPath := range attachmentPaths {
		system_model.RemoveStorageWithNotice(ctx, storage.Attachments, "Delete issue attachment", attachmentPath)
	}

	// delete pull request related git data
	if issue.IsPull {
		if err := issue.PullRequest.LoadBaseRepo(ctx); err != nil {
			return err
		}
		if err := git.RemoveRef(ctx, issue.PullRequest.BaseRepo, issue.PullRequest.GetGitHeadRefName()); err != nil {
			return err
		}
	}

	notify_service.DeleteIssue(ctx, doer, issue)

	return nil
}

// GetRefEndNamesAndURLs retrieves the ref end names (e.g. refs/heads/branch-name -> branch-name)
// and their respective URLs.
func GetRefEndNamesAndURLs(issues []*issues_model.Issue, repoLink string) (map[int64]string, map[int64]string) {
	issueRefEndNames := make(map[int64]string, len(issues))
	issueRefURLs := make(map[int64]string, len(issues))
	for _, issue := range issues {
		if issue.Ref != "" {
			ref := git.RefName(issue.Ref)
			issueRefEndNames[issue.ID] = ref.ShortName()
			issueRefURLs[issue.ID] = repoLink + "/src/" + ref.RefWebLinkPath()
		}
	}
	return issueRefEndNames, issueRefURLs
}

// deleteIssue deletes the issue
func deleteIssue(ctx context.Context, issue *issues_model.Issue) ([]string, error) {
	return db.WithTx2(ctx, func(ctx context.Context) ([]string, error) {
		if _, err := db.GetEngine(ctx).ID(issue.ID).NoAutoCondition().Delete(issue); err != nil {
			return nil, err
		}

		if err := issues_model.DecrRepoIssueNumbers(ctx, issue.RepoID, issue.IsPull, true, issue.IsClosed); err != nil {
			return nil, err
		}

		if err := issues_model.UpdateMilestoneCounters(ctx, issue.MilestoneID); err != nil {
			return nil, fmt.Errorf("error updating counters for milestone id %d: %w",
				issue.MilestoneID, err)
		}

		if err := activities_model.DeleteIssueActions(ctx, issue.RepoID, issue.ID, issue.Index); err != nil {
			return nil, err
		}

		// find attachments related to this issue and remove them
		if err := issue.LoadAttachments(ctx); err != nil {
			return nil, err
		}

		var attachmentPaths []string
		for i := range issue.Attachments {
			attachmentPaths = append(attachmentPaths, issue.Attachments[i].RelativePath())
		}

		// delete all database data still assigned to this issue
		if err := db.DeleteBeans(ctx,
			&issues_model.ContentHistory{IssueID: issue.ID},
			&issues_model.Comment{IssueID: issue.ID},
			&issues_model.IssueLabel{IssueID: issue.ID},
			&issues_model.IssueDependency{IssueID: issue.ID},
			&issues_model.IssueAssignees{IssueID: issue.ID},
			&issues_model.IssueUser{IssueID: issue.ID},
			&activities_model.Notification{IssueID: issue.ID},
			&issues_model.Reaction{IssueID: issue.ID},
			&issues_model.IssueWatch{IssueID: issue.ID},
			&issues_model.Stopwatch{IssueID: issue.ID},
			&issues_model.TrackedTime{IssueID: issue.ID},
			&project_model.ProjectIssue{IssueID: issue.ID},
			&repo_model.Attachment{IssueID: issue.ID},
			&issues_model.PullRequest{IssueID: issue.ID},
			&issues_model.Comment{RefIssueID: issue.ID},
			&issues_model.IssueDependency{DependencyID: issue.ID},
			&issues_model.Comment{DependentIssueID: issue.ID},
			&issues_model.IssuePin{IssueID: issue.ID},
		); err != nil {
			return nil, err
		}

		return attachmentPaths, nil
	})
}

// DeleteOrphanedIssues delete issues without a repo
func DeleteOrphanedIssues(ctx context.Context) (err error) {
	ctx, span := tracer.Start(ctx, "issue_orphans_delete", trace.WithAttributes(
		attribute.Int64("orphan_issues_before", countOrphanIssues(ctx)),
	))
	defer func() {
		outcome := "done"
		if err != nil {
			outcome = "failed"
			failSpan(span, err)
		}
		span.SetAttributes(attribute.String("outcome", outcome), attribute.Int64("orphan_issues_left", countOrphanIssues(ctx)))
		span.End()
	}()
	var attachmentPaths []string
	err = db.WithTx(ctx, func(ctx context.Context) error {
		repoIDs, err := issues_model.GetOrphanedIssueRepoIDs(ctx)
		if err != nil {
			return err
		}
		span.SetAttributes(attribute.Int("orphan_repos_found", len(repoIDs)))
		for i := range repoIDs {
			paths, err := DeleteIssuesByRepoID(ctx, repoIDs[i])
			if err != nil {
				return err
			}
			attachmentPaths = append(attachmentPaths, paths...)
		}
		return nil
	})
	if err != nil {
		return err
	}

	// Remove issue attachment files.
	for i := range attachmentPaths {
		system_model.RemoveStorageWithNotice(ctx, storage.Attachments, "Delete issue attachment", attachmentPaths[i])
	}
	return nil
}

// DeleteIssuesByRepoID deletes issues by repositories id
func DeleteIssuesByRepoID(ctx context.Context, repoID int64) (attachmentPaths []string, err error) {
	ctx, span := tracer.Start(ctx, "issue_repo_purge", trace.WithAttributes(
		attribute.Int64("repo_id", repoID),
		attribute.Int64("issues_before", countRows(ctx, "issue", "repo_id = ?", repoID)),
	))
	deleted := 0
	defer func() {
		outcome := "done"
		if err != nil {
			outcome = "failed"
			failSpan(span, err)
		}
		span.SetAttributes(
			attribute.String("outcome", outcome),
			attribute.Int("issues_deleted", deleted),
			attribute.Int64("issues_left", countRows(ctx, "issue", "repo_id = ?", repoID)),
		)
		span.End()
	}()
	for {
		issues := make([]*issues_model.Issue, 0, db.DefaultMaxInSize)
		if err := db.GetEngine(ctx).
			Where("repo_id = ?", repoID).
			Limit(db.DefaultMaxInSize).
			Find(&issues); err != nil {
			return nil, err
		}

		if len(issues) == 0 {
			break
		}

		for _, issue := range issues {
			issueAttachPaths, err := deleteIssue(ctx, issue)
			if err != nil {
				return nil, fmt.Errorf("deleteIssue [issue_id: %d]: %w", issue.ID, err)
			}

			attachmentPaths = append(attachmentPaths, issueAttachPaths...)
			deleted++
		}
	}

	return attachmentPaths, err
}

// CanSelfChangeOrAccessContent checks whether the doer can access the content:
// * If the doer is the content poster, then the doer can access the content if they have read access to issues.
// * If the doer is not the content poster, then the doer can access the content if they have the required access mode to the unit type (issues or pull requests).
// * If the issue is locked, then the doer can only access the content if they have write access.
func CanSelfChangeOrAccessContent(doer *user_model.User, doerPerm access_model.Permission, refIssue *issues_model.Issue, contentPosterID int64, accessMode perm.AccessMode) bool {
	unitType := util.Iif(refIssue.IsPull, unit.TypePullRequests, unit.TypeIssues)
	if doer == nil || !doerPerm.CanAccess(perm.AccessModeRead, unitType) {
		return false
	}
	ok := doer.ID == contentPosterID || doerPerm.CanAccess(accessMode, unitType)
	if !ok {
		return false
	}
	// TODO: the UI can also be updated in the future to hide the "edit" menu
	if refIssue.IsLocked && !doerPerm.CanWrite(unitType) {
		return false
	}
	return true
}

// IsLockedForDoer returns whether the lock keeps a doer with perm from commenting
func IsLockedForDoer(issue *issues_model.Issue, perm access_model.Permission) bool {
	return issue.IsLocked && !perm.CanWriteIssuesOrPulls(issue.IsPull)
}
