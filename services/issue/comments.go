// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package issue

import (
	"context"
	"errors"
	"fmt"

	"gitea.dev/models/db"
	issues_model "gitea.dev/models/issues"
	access_model "gitea.dev/models/perm/access"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/cache"
	"gitea.dev/modules/git"
	"gitea.dev/modules/json"
	"gitea.dev/modules/log"
	"gitea.dev/modules/timeutil"
	git_service "gitea.dev/services/git"
	notify_service "gitea.dev/services/notify"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"xorm.io/builder"
)

// CreateRefComment creates a commit reference comment to issue.
func CreateRefComment(ctx context.Context, doer *user_model.User, repo *repo_model.Repository, issue *issues_model.Issue, content, commitSHA string) (err error) {
	commitRefComments := func() int64 {
		return countRows(ctx, "comment", "`type` = ? AND issue_id = ? AND commit_sha = ?", issues_model.CommentTypeCommitRef, issue.ID, commitSHA)
	}
	ctx, span := tracer.Start(ctx, "issue_commit_ref_comment", trace.WithAttributes(append(blockAttrs(ctx, doer, issue.PosterID, repo.OwnerID),
		attribute.Int64("issue_id", issue.ID),
		attribute.Int64("repo_id", repo.ID),
		attribute.String("commit_sha", commitSHA),
		attribute.Int64("commit_ref_comments_before", commitRefComments()),
	)...))
	outcome := ""
	defer func() {
		if outcome == "" {
			outcome = writeOutcome(span, err)
		}
		span.SetAttributes(attribute.String("outcome", outcome), attribute.Int64("commit_ref_comments_after", commitRefComments()))
		span.End()
	}()
	if len(commitSHA) == 0 {
		return errors.New("cannot create reference with empty commit SHA")
	}

	if err := refusedIfBlocked(ctx, span, doer, issue.PosterID, repo); err != nil {
		return err
	}

	// Check if same reference from same commit has already existed.
	has, err := db.Exist[issues_model.Comment](ctx, builder.Eq{
		"`type`":     issues_model.CommentTypeCommitRef,
		"issue_id":   issue.ID,
		"commit_sha": commitSHA,
	})
	if err != nil {
		return fmt.Errorf("check reference comment: %w", err)
	} else if has {
		outcome = "skipped_exists"
		return nil
	}

	_, err = issues_model.CreateComment(ctx, &issues_model.CreateCommentOptions{
		Type:      issues_model.CommentTypeCommitRef,
		Doer:      doer,
		Repo:      repo,
		Issue:     issue,
		CommitSHA: commitSHA,
		Content:   content,
	})
	return err
}

// CreateIssueComment creates a plain issue comment.
func CreateIssueComment(ctx context.Context, doer *user_model.User, repo *repo_model.Repository, issue *issues_model.Issue, content string, attachments []string) (comment *issues_model.Comment, err error) {
	ctx, span := tracer.Start(ctx, "issue_comment_post", trace.WithAttributes(append(blockAttrs(ctx, doer, issue.PosterID, repo.OwnerID),
		attribute.Int64("issue_id", issue.ID),
		attribute.Int64("repo_id", repo.ID),
		attribute.Int("attachments_requested", len(attachments)),
	)...))
	defer func() {
		span.SetAttributes(attribute.String("outcome", writeOutcome(span, err)))
		if comment != nil && err == nil {
			span.SetAttributes(
				attribute.Int64("comment_id", comment.ID),
				attribute.Int64("comment_poster_id_after", readInt(ctx, "comment", "poster_id", comment.ID)),
				attribute.Int64("comment_issue_id_after", readInt(ctx, "comment", "issue_id", comment.ID)),
				attribute.Int64("comment_attachments_after", countRows(ctx, "attachment", "comment_id = ?", comment.ID)),
			)
		}
		span.End()
	}()
	if err := refusedIfBlocked(ctx, span, doer, issue.PosterID, repo); err != nil {
		return nil, err
	}

	comment, err = issues_model.CreateComment(ctx, &issues_model.CreateCommentOptions{
		Type:        issues_model.CommentTypeComment,
		Doer:        doer,
		Repo:        repo,
		Issue:       issue,
		Content:     content,
		Attachments: attachments,
	})
	if err != nil {
		return nil, err
	}

	mentions, err := issues_model.FindAndUpdateIssueMentions(ctx, issue, doer, comment.Content)
	if err != nil {
		return nil, err
	}

	// reload issue to ensure it has the latest data, especially the number of comments
	issue, err = issues_model.GetIssueByID(ctx, issue.ID)
	if err != nil {
		return nil, err
	}

	notify_service.CreateIssueComment(ctx, doer, repo, issue, comment, mentions)

	return comment, nil
}

// UpdateComment updates information of comment.
func UpdateComment(ctx context.Context, c *issues_model.Comment, contentVersion int, doer *user_model.User, oldContent string) (err error) {
	contentHistory := func() int64 {
		return countRows(ctx, "issue_content_history", "issue_id = ? AND comment_id = ?", c.IssueID, c.ID)
	}
	ctx, span := tracer.Start(ctx, "issue_comment_edit", trace.WithAttributes(
		attribute.Int64("comment_id", c.ID),
		attribute.Int64("issue_id", c.IssueID),
		attribute.String("comment_type", c.Type.String()),
		attribute.Bool("comment_content_changed", c.Content != oldContent),
		attribute.Int64("content_history_before", contentHistory()),
	))
	defer func() {
		span.SetAttributes(attribute.String("outcome", writeOutcome(span, err)), attribute.Int64("content_history_after", contentHistory()))
		span.End()
	}()
	if err := c.LoadIssue(ctx); err != nil {
		return err
	}
	if err := c.Issue.LoadRepo(ctx); err != nil {
		return err
	}
	span.SetAttributes(blockAttrs(ctx, doer, c.Issue.PosterID, c.Issue.Repo.OwnerID)...)

	if err := refusedIfBlocked(ctx, span, doer, c.Issue.PosterID, c.Issue.Repo); err != nil {
		return err
	}

	needsContentHistory := c.Content != oldContent && c.Type.HasContentSupport()
	if needsContentHistory {
		hasContentHistory, err := issues_model.HasIssueContentHistory(ctx, c.IssueID, c.ID)
		if err != nil {
			return err
		}
		if !hasContentHistory {
			if err = issues_model.SaveIssueContentHistory(ctx, c.PosterID, c.IssueID, c.ID,
				c.CreatedUnix, oldContent, true); err != nil {
				return err
			}
		}
	}

	if err := issues_model.UpdateComment(ctx, c, contentVersion, doer); err != nil {
		return err
	}

	if needsContentHistory {
		err := issues_model.SaveIssueContentHistory(ctx, doer.ID, c.IssueID, c.ID, timeutil.TimeStampNow(), c.Content, false)
		if err != nil {
			return err
		}
	}

	notify_service.UpdateComment(ctx, doer, c, oldContent)

	return nil
}

// DeleteComment deletes the comment
func DeleteComment(ctx context.Context, doer *user_model.User, comment *issues_model.Comment) error {
	err := db.WithTx(ctx, func(ctx context.Context) error {
		return issues_model.DeleteComment(ctx, comment)
	})
	if err != nil {
		return err
	}

	notify_service.DeleteComment(ctx, doer, comment)

	return nil
}

// LoadCommentPushCommits Load push commits
func LoadCommentPushCommits(ctx context.Context, c *issues_model.Comment) (err error) {
	if c.Content == "" || c.Commits != nil || c.Type != issues_model.CommentTypePullRequestPush {
		return nil
	}
	ctx, span := tracer.Start(ctx, "issue_push_comment_load", trace.WithAttributes(attribute.Int64("comment_id", c.ID)))
	outcome := "failed"
	defer func() {
		if err != nil {
			failSpan(span, err)
		}
		span.SetAttributes(attribute.String("outcome", outcome), attribute.Int64("push_commits_loaded", int64(len(c.Commits))))
		span.End()
	}()

	var data issues_model.PushActionContent
	if err := json.Unmarshal([]byte(c.Content), &data); err != nil {
		log.Debug("Unmarshal: %v", err) // no need to show 500 error to end user when the JSON is broken
		outcome = "failed_bad_content"
		failSpan(span, err)
		return nil
	}

	c.IsForcePush = data.IsForcePush
	span.SetAttributes(attribute.Bool("is_force_push", data.IsForcePush), attribute.Int("push_commit_ids", len(data.CommitIDs)))

	if c.IsForcePush {
		if len(data.CommitIDs) != 2 {
			outcome = "failed_bad_content"
			failSpan(span, errors.New("force push comment without its old and new commit"))
			return nil
		}
		c.OldCommit, c.NewCommit = data.CommitIDs[0], data.CommitIDs[1]
		outcome = "loaded"
	} else {
		if err := c.LoadIssue(ctx); err != nil {
			return err
		}
		if err := c.Issue.LoadRepo(ctx); err != nil {
			return err
		}

		gitRepo, closer, err := git.RepositoryFromContextOrOpen(ctx, c.Issue.Repo)
		if err != nil {
			return err
		}
		defer closer.Close()

		c.Commits, err = git_service.ConvertFromGitCommit(ctx, gitRepo.GetCommitsFromIDs(ctx, data.CommitIDs), c.Issue.Repo, "") // no current ref sub path for PR commit list
		if err != nil {
			log.Debug("ConvertFromGitCommit: %v", err) // no need to show 500 error to end user when the commit does not exist
			outcome = "failed_commits"
			failSpan(span, err)
			return nil
		}
		c.CommitsNum = int64(len(c.Commits))
		outcome = "loaded"
	}

	return nil
}

// FilterReadableComments drops comments pointing at issues doer cannot read and loads RefRepo of the rest
func FilterReadableComments(ctx context.Context, doer *user_model.User, perm access_model.Permission, issue *issues_model.Issue, comments issues_model.CommentList) (_ issues_model.CommentList, err error) {
	ctx, span := tracer.Start(ctx, "issue_comments_ref_filter", trace.WithAttributes(
		attribute.Int64("actor_id", doerID(doer)),
		attribute.Bool("actor_is_admin", doer != nil && doer.IsAdmin),
		attribute.Int64("issue_id", issue.ID),
		attribute.Int("comments_considered", len(comments)),
	))
	var refComments, hidden, refPrivate int
	deniedRepos := make(map[int64]bool)
	defer func() {
		outcome := "done"
		if err != nil {
			outcome = "failed"
			failSpan(span, err)
		}
		span.SetAttributes(
			attribute.String("outcome", outcome),
			attribute.Int("ref_comments", refComments),
			attribute.Int("ref_comments_private_repo", refPrivate),
			attribute.Int("ref_repos_denied", len(deniedRepos)),
			attribute.Int("comments_hidden", hidden),
		)
		span.End()
	}()
	type refTarget struct {
		repo *repo_model.Repository
		perm access_model.Permission
	}
	targets := cache.NewEphemeralCache()
	targets.Put("ref-target", issue.RepoID, refTarget{issue.Repo, perm})
	getRepoPerm := func(refRepoID int64) (refTarget, error) {
		return cache.GetWithEphemeralCache(ctx, targets, "ref-target", refRepoID, func(ctx context.Context, repoID int64) (refTarget, error) {
			repo, err := repo_model.GetRepositoryByID(ctx, repoID)
			if err != nil {
				return refTarget{}, err
			}
			repoPerm, err := access_model.GetDoerRepoPermission(ctx, repo, doer)
			return refTarget{repo, repoPerm}, err
		})
	}

	readable := comments[:0]
	for _, c := range comments {
		var refRepoID int64
		var refIsPull bool
		switch {
		case issues_model.CommentTypeIsRef(c.Type):
			refRepoID, refIsPull = c.RefRepoID, c.RefIsPull
		case c.Type == issues_model.CommentTypeAddDependency || c.Type == issues_model.CommentTypeRemoveDependency:
			if err := c.LoadDepIssueDetails(ctx); err != nil && !issues_model.IsErrIssueNotExist(err) {
				return nil, err
			}
			if c.DependentIssue != nil {
				refRepoID, refIsPull = c.DependentIssue.RepoID, c.DependentIssue.IsPull
			}
		}
		if refRepoID != 0 {
			refComments++
			target, err := getRepoPerm(refRepoID)
			if err != nil {
				return nil, err
			}
			if target.repo != nil && target.repo.IsPrivate {
				refPrivate++
			}
			if !target.perm.CanReadIssuesOrPulls(refIsPull) {
				deniedRepos[refRepoID] = true
				hidden++
				continue
			}
			c.RefRepo = target.repo
			if c.DependentIssue != nil {
				c.DependentIssue.Repo = target.repo
			}
		}
		readable = append(readable, c)
	}
	return readable, nil
}
