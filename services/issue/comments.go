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
	"gitea.dev/modules/logika"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"
	git_service "gitea.dev/services/git"
	notify_service "gitea.dev/services/notify"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"xorm.io/builder"
)

// CreateRefComment creates a commit reference comment to issue.
func CreateRefComment(ctx context.Context, doer *user_model.User, repo *repo_model.Repository, issue *issues_model.Issue, content, commitSHA string) error {
	if len(commitSHA) == 0 {
		return errors.New("cannot create reference with empty commit SHA")
	}

	if user_model.IsUserBlockedBy(ctx, doer, issue.PosterID, repo.OwnerID) {
		if !access_model.IsUserRepoAdmin(ctx, repo, doer) {
			return user_model.ErrBlockedUser
		}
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
func CreateIssueComment(ctx context.Context, doer *user_model.User, repo *repo_model.Repository, issue *issues_model.Issue, content string, attachments []string) (_ *issues_model.Comment, err error) {
	ctx, span := logika.Tracer.Start(ctx, "issue_comment_post", trace.WithAttributes(
		attribute.Int64("issue_id", issue.ID),
		attribute.Int64("repo_id", repo.ID),
		attribute.Int64("repo_owner_id", repo.OwnerID),
		attribute.Int64("user_id", doer.ID),
		attribute.Int64("issue_poster_id", issue.PosterID),
		attribute.Int64("comment_attachments_requested", int64(len(attachments))),
	))
	outcome := "error"
	defer func() {
		span.SetAttributes(attribute.String("outcome", outcome))
		if outcome == "error" {
			logika.Fail(span, err)
		}
		span.End()
	}()

	blocked := user_model.IsUserBlockedBy(ctx, doer, issue.PosterID, repo.OwnerID)
	span.SetAttributes(attribute.Bool("doer_blocked_by_poster_or_owner", blocked))
	if blocked {
		isAdmin := access_model.IsUserRepoAdmin(ctx, repo, doer)
		span.SetAttributes(attribute.Bool("doer_is_repo_admin", isAdmin))
		if !isAdmin {
			outcome = "refused_blocked_user"
			return nil, user_model.ErrBlockedUser
		}
	}

	comment, err := issues_model.CreateComment(ctx, &issues_model.CreateCommentOptions{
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

	span.SetAttributes(
		attribute.Int64("comment_id", comment.ID),
		attribute.Int64("comment_mention_count", int64(len(mentions))),
		attribute.Int64("issue_num_comments_stored", int64(issue.NumComments)),
	)
	if n, countErr := db.GetEngine(ctx).Where("comment_id = ?", comment.ID).Count(new(repo_model.Attachment)); countErr == nil {
		span.SetAttributes(attribute.Int64("comment_attachments_stored", n))
	}
	notify_service.CreateIssueComment(ctx, doer, repo, issue, comment, mentions)

	outcome = "posted"
	return comment, nil
}

// UpdateComment updates information of comment.
func UpdateComment(ctx context.Context, c *issues_model.Comment, contentVersion int, doer *user_model.User, oldContent string) (err error) {
	ctx, span := logika.Tracer.Start(ctx, "issue_comment_edit", trace.WithAttributes(
		attribute.Int64("comment_id", c.ID),
		attribute.Int64("issue_id", c.IssueID),
		attribute.Int64("user_id", doer.ID),
		attribute.Int64("comment_poster_id", c.PosterID),
		attribute.Int64("comment_type", int64(c.Type)),
		attribute.Int64("issue_content_version_read", int64(contentVersion)),
	))
	outcome := "error"
	defer func() {
		span.SetAttributes(attribute.String("outcome", outcome))
		if outcome == "error" {
			logika.Fail(span, err)
		}
		span.End()
	}()

	if err := c.LoadIssue(ctx); err != nil {
		return err
	}
	if err := c.Issue.LoadRepo(ctx); err != nil {
		return err
	}

	blocked := user_model.IsUserBlockedBy(ctx, doer, c.Issue.PosterID, c.Issue.Repo.OwnerID)
	span.SetAttributes(attribute.Bool("doer_blocked_by_poster_or_owner", blocked))
	if blocked {
		isAdmin := access_model.IsUserRepoAdmin(ctx, c.Issue.Repo, doer)
		span.SetAttributes(attribute.Bool("doer_is_repo_admin", isAdmin))
		if !isAdmin {
			outcome = "refused_blocked_user"
			return user_model.ErrBlockedUser
		}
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

	span.SetAttributes(attribute.Bool("comment_content_changed", c.Content != oldContent))
	if err := issues_model.UpdateComment(ctx, c, contentVersion, doer); err != nil {
		if errors.Is(err, issues_model.ErrCommentAlreadyChanged) {
			outcome = "refused_changed_concurrently"
		}
		return err
	}

	if needsContentHistory {
		err := issues_model.SaveIssueContentHistory(ctx, doer.ID, c.IssueID, c.ID, timeutil.TimeStampNow(), c.Content, false)
		if err != nil {
			return err
		}
	}

	if needsContentHistory {
		if n, countErr := db.GetEngine(ctx).Where("comment_id = ?", c.ID).Count(new(issues_model.ContentHistory)); countErr == nil {
			span.SetAttributes(attribute.Int64("issue_content_history_rows", n))
		}
	}
	notify_service.UpdateComment(ctx, doer, c, oldContent)

	outcome = "edited"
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
func LoadCommentPushCommits(ctx context.Context, c *issues_model.Comment) error {
	if c.Content == "" || c.Commits != nil || c.Type != issues_model.CommentTypePullRequestPush {
		return nil
	}

	var data issues_model.PushActionContent
	if err := json.Unmarshal([]byte(c.Content), &data); err != nil {
		log.Debug("Unmarshal: %v", err) // no need to show 500 error to end user when the JSON is broken
		return nil
	}

	c.IsForcePush = data.IsForcePush

	if c.IsForcePush {
		if len(data.CommitIDs) != 2 {
			return nil
		}
		c.OldCommit, c.NewCommit = data.CommitIDs[0], data.CommitIDs[1]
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
		} else {
			c.CommitsNum = int64(len(c.Commits))
		}
	}

	return nil
}

// FilterReadableComments drops comments pointing at issues doer cannot read and loads RefRepo of the rest
func FilterReadableComments(ctx context.Context, doer *user_model.User, perm access_model.Permission, issue *issues_model.Issue, comments issues_model.CommentList) (_ issues_model.CommentList, err error) {
	ctx, span := logika.Tracer.Start(ctx, "comment_visibility_filter", trace.WithAttributes(
		attribute.Int64("issue_id", issue.ID),
		attribute.Int64("repo_id", issue.RepoID),
		attribute.Int64("user_id", func() int64 {
			if doer == nil {
				return 0
			}
			return doer.ID
		}()),
		attribute.Int64("timeline_comments_in", int64(len(comments))),
	))
	dropped := 0
	var kept issues_model.CommentList
	defer func() {
		if err == nil {
			span.SetAttributes(
				attribute.Int64("timeline_comments_dropped", int64(dropped)),
				attribute.Int64("timeline_comments_out", int64(len(kept))),
				attribute.Int64("timeline_comments_unreadable_refs", unreadableRefs(ctx, doer, kept)),
			)
		}
		endSpan(span, util.Iif(err == nil, "filtered", "error"), err)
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
			target, err := getRepoPerm(refRepoID)
			if err != nil {
				return nil, err
			}
			if !target.perm.CanReadIssuesOrPulls(refIsPull) {
				dropped++
				continue
			}
			c.RefRepo = target.repo
			if c.DependentIssue != nil {
				c.DependentIssue.Repo = target.repo
			}
		}
		readable = append(readable, c)
	}
	kept = readable
	return readable, nil
}

// unreadableRefs counts the comments that point at another repository the doer cannot read, checked again without the
// filter's per-repository cache.
func unreadableRefs(ctx context.Context, doer *user_model.User, comments issues_model.CommentList) int64 {
	var n int64
	readable := map[int64]bool{}
	for _, c := range comments {
		refRepoID, refIsPull := c.RefRepoID, c.RefIsPull
		if !issues_model.CommentTypeIsRef(c.Type) {
			if c.DependentIssue == nil {
				continue
			}
			refRepoID, refIsPull = c.DependentIssue.RepoID, c.DependentIssue.IsPull
		}
		if refRepoID == 0 {
			continue
		}
		key := refRepoID*2 + util.Iif(refIsPull, int64(1), 0)
		ok, seen := readable[key]
		if !seen {
			repo, err := repo_model.GetRepositoryByID(ctx, refRepoID)
			if err != nil {
				continue
			}
			repoPerm, err := access_model.GetDoerRepoPermission(ctx, repo, doer)
			if err != nil {
				continue
			}
			ok = repoPerm.CanReadIssuesOrPulls(refIsPull)
			readable[key] = ok
		}
		if !ok {
			n++
		}
	}
	return n
}

func endSpan(span trace.Span, outcome string, err error) {
	span.SetAttributes(attribute.String("outcome", outcome))
	if outcome == "error" {
		logika.Fail(span, err)
	}
	span.End()
}
