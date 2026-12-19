// Copyright 2021 Gitea. All rights reserved.
// SPDX-License-Identifier: MIT

package automerge

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"gitea.dev/models/db"
	git_model "gitea.dev/models/git"
	issues_model "gitea.dev/models/issues"
	access_model "gitea.dev/models/perm/access"
	pull_model "gitea.dev/models/pull"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/git"
	"gitea.dev/modules/graceful"
	"gitea.dev/modules/log"
	"gitea.dev/modules/process"
	"gitea.dev/modules/queue"
	"gitea.dev/modules/timeutil"
	"gitea.dev/services/automergequeue"
	notify_service "gitea.dev/services/notify"
	pull_service "gitea.dev/services/pull"
	repo_service "gitea.dev/services/repository"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// Init runs the task queue to that handles auto merges
func Init(ctx context.Context) error {
	notify_service.RegisterNotifier(NewNotifier())

	automergequeue.AutoMergeQueue = queue.CreateUniqueQueue(graceful.GetManager().ShutdownContext(), "pr_auto_merge",
		func(items ...automergequeue.AutoMergeItem) (unhandled []automergequeue.AutoMergeItem) {
			for _, item := range items {
				handleAutoMergeItem(item)
			}
			return nil
		},
	)
	if automergequeue.AutoMergeQueue == nil {
		return errors.New("unable to create pr_auto_merge queue")
	}
	go graceful.GetManager().RunWithCancel(automergequeue.AutoMergeQueue)
	populateRecentAutoMergeItems(ctx)
	return nil
}

func populateRecentAutoMergeItems(ctx context.Context) {
	since := timeutil.TimeStampNow().AddDuration(-24 * time.Hour)
	ctx, span := tracer.Start(ctx, "pull_auto_merge_requeue", trace.WithAttributes(
		attribute.Int64("auto_merges_since_unix", int64(since)),
		attribute.Int64("auto_merges_recent_counted", countRecentAutoMerges(ctx, since)),
	))
	var found, queued, missing int
	outcome := "done"
	defer func() {
		span.SetAttributes(
			attribute.String("outcome", outcome),
			attribute.Int("auto_merges_recent_found", found),
			attribute.Int("auto_merges_requeued", queued),
			attribute.Int("auto_merges_pull_missing", missing),
		)
		span.End()
	}()
	// in case Gitea's restart aborted some scheduled auto-merge pull requests, try to re-start the recent ones
	pullIDs, err := pull_model.GetScheduledMergePullIDsSince(ctx, since)
	if err != nil {
		log.Error("Failed to get recent scheduled auto-merge pull requests: %v", err)
		outcome = "failed"
		failSpan(span, err)
		return
	}
	found = len(pullIDs)
	for _, pullID := range pullIDs {
		pull, err := issues_model.GetPullRequestByID(ctx, pullID)
		if err != nil {
			log.Error("Failed to get scheduled pull request [%d]: %v", pullID, err)
			missing++
			failSpan(span, err)
			continue
		}
		automergequeue.StartAutoMergeCheckByPullHead(ctx, pull)
		queued++
	}
}

// countRecentAutoMerges counts, apart from the requeue's lookup, the auto merges scheduled since the cutoff
func countRecentAutoMerges(ctx context.Context, since timeutil.TimeStamp) int64 {
	n, err := db.GetEngine(ctx).Table("pull_auto_merge").Where("created_unix >= ?", since).Count()
	if err != nil {
		failSpan(trace.SpanFromContext(ctx), err)
		return -1
	}
	return n
}

// ScheduleAutoMerge if schedule is false and no error, pull can be merged directly
func ScheduleAutoMerge(ctx context.Context, doer *user_model.User, pull *issues_model.PullRequest, style repo_model.MergeStyle, message string, deleteBranchAfterMerge bool) (scheduled bool, err error) {
	ctx, span := tracer.Start(ctx, "pull_auto_merge_schedule", trace.WithAttributes(
		attribute.Int64("pull_id", pull.ID),
		attribute.Int64("actor_id", doer.ID),
		attribute.String("merge_style", string(style)),
		attribute.Int64("scheduled_auto_merges_before", countAutoMerges(ctx, pull.ID)),
	))
	defer func() {
		outcome := "done"
		if err != nil {
			outcome = "failed"
			if pull_model.IsErrAlreadyScheduledToAutoMerge(err) {
				outcome = "refused_already_scheduled"
			} else {
				failSpan(span, err)
			}
		}
		span.SetAttributes(attribute.String("outcome", outcome), attribute.Int64("scheduled_auto_merges_after", countAutoMerges(ctx, pull.ID)))
		span.End()
	}()
	err = db.WithTx(ctx, func(ctx context.Context) error {
		if err := pull_model.ScheduleAutoMerge(ctx, doer, pull.ID, style, message, deleteBranchAfterMerge); err != nil {
			return err
		}
		_, err = issues_model.CreateAutoMergeComment(ctx, issues_model.CommentTypePRScheduledToAutoMerge, pull, doer)
		return err
	})
	// Old code made "scheduled" to be true after "ScheduleAutoMerge", but it's not right:
	// If the transaction rolls back, then the pull request is not scheduled to auto merge.
	// So we should only set "scheduled" to true if there is no error.
	scheduled = err == nil
	if scheduled {
		log.Trace("Pull request [%d] scheduled for auto merge with style [%s] and message [%s]", pull.ID, style, message)
		automergequeue.StartAutoMergeCheckByPullHead(ctx, pull)
	}
	return scheduled, err
}

// RemoveScheduledAutoMerge cancels a previously scheduled pull request
func RemoveScheduledAutoMerge(ctx context.Context, doer *user_model.User, pull *issues_model.PullRequest) (err error) {
	ctx, span := tracer.Start(ctx, "pull_auto_merge_unschedule", trace.WithAttributes(
		attribute.Int64("pull_id", pull.ID),
		attribute.Int64("actor_id", doer.ID),
		attribute.Int64("scheduled_auto_merges_before", countAutoMerges(ctx, pull.ID)),
	))
	defer func() {
		if err != nil {
			failSpan(span, err)
		}
		span.SetAttributes(attribute.Int64("scheduled_auto_merges_after", countAutoMerges(ctx, pull.ID)))
		span.End()
	}()
	return db.WithTx(ctx, func(ctx context.Context) error {
		if n, err := pull_model.DeleteScheduledAutoMerge(ctx, pull.ID); err != nil {
			return err
		} else if n == 0 {
			return nil
		}
		_, err := issues_model.CreateAutoMergeComment(ctx, issues_model.CommentTypePRUnScheduledToAutoMerge, pull, doer)
		return err
	})
}

func countAutoMerges(ctx context.Context, pullID int64) int64 {
	n, err := db.GetEngine(ctx).Table("pull_auto_merge").Where("pull_id=?", pullID).Count()
	if err != nil {
		failSpan(trace.SpanFromContext(ctx), err)
		return -1
	}
	return n
}

var errSkipAutoMerge = errors.New("skip auto merge")

func handleAutoMergeItem(item automergequeue.AutoMergeItem) {
	ctx, _, finished := process.GetManager().AddContext(graceful.GetManager().HammerContext(), "AutoMerge: "+string(item))
	defer finished()

	fields := strings.Split(string(item), ":")
	if len(fields) != 3 || fields[0] != "pr" {
		return
	}
	pullIDStr, headCommitID := fields[1], fields[2]
	pullID, _ := strconv.ParseInt(pullIDStr, 10, 64)
	ctx, span := tracer.Start(ctx, "pull_auto_merge", trace.WithNewRoot(), trace.WithAttributes(
		attribute.Int64("pull_id", pullID),
		attribute.String("expected_head_sha", headCommitID),
	))
	outcome := "failed"
	defer func() {
		span.SetAttributes(attribute.String("outcome", outcome))
		span.End()
	}()
	pr, err := issues_model.GetPullRequestByID(ctx, pullID)
	if err != nil {
		log.Error("AutoMerge: GetPullRequestByID[%d]: %v", pullID, err)
		failSpan(span, err)
		return
	}

	err = handlePullRequestAutoMerge(ctx, pr, headCommitID)
	if errors.Is(err, errSkipAutoMerge) {
		log.Debug("AutoMerge: skipping pull request [%d] auto merge: %v", pullID, err)
		outcome = autoMergeSkipOutcome(err)
	} else if err != nil {
		log.Error("AutoMerge: failed to auto merge pull request [%d]: %v", pullID, err)
		failSpan(span, err)
	} else {
		log.Info("AutoMerge: auto merge pull request [%d]", pullID)
		outcome = "done"
	}
}

type autoMergeSkip string

func (s autoMergeSkip) Error() string { return string(s) }

func autoMergeSkipOutcome(err error) string {
	var skip autoMergeSkip
	if errors.As(err, &skip) {
		return "skipped_" + string(skip)
	}
	return "skipped"
}

// handlePullRequestAutoMerge merge the pull request if all checks are successful
func handlePullRequestAutoMerge(ctx context.Context, pr *issues_model.PullRequest, expectedHeadCommitID string) error {
	span := trace.SpanFromContext(ctx)
	if err := pr.LoadIssue(ctx); err != nil {
		failSpan(span, err)
	}
	isWIP := pr.IsWorkInProgress(ctx)
	span.SetAttributes(
		attribute.Int64("repo_id", pr.BaseRepoID),
		attribute.Bool("pr_has_merged", pr.HasMerged),
		attribute.Bool("issue_is_closed", pr.Issue != nil && pr.Issue.IsClosed),
		attribute.String("pr_status", pull_service.PullRequestStatusName(pr.Status)),
		attribute.Bool("pr_is_work_in_progress", isWIP),
	)
	if (pr.Issue != nil && pr.Issue.IsClosed) || pr.HasMerged {
		// if the PR has been closed or merged, delete the automerge record and skip
		_, err := pull_model.DeleteScheduledAutoMerge(ctx, pr.ID)
		span.SetAttributes(attribute.Int64("scheduled_auto_merges_after", countAutoMerges(ctx, pr.ID)))
		if err != nil {
			return errors.Join(errSkipAutoMerge, err)
		}
		return errors.Join(errSkipAutoMerge, autoMergeSkip("closed_or_merged"))
	}

	if !pr.IsStatusMergeable() || isWIP {
		// quick check: if the PR can't be merged, just skip
		return errors.Join(errSkipAutoMerge, autoMergeSkip("not_mergeable"), errors.New("pull request is not mergeable or is work in progress"))
	}

	// Check if there is a scheduled pr in the db
	exists, scheduledPRM, err := pull_model.GetScheduledMergeByPullID(ctx, pr.ID)
	if err != nil {
		return fmt.Errorf("failed to get scheduled auto-merge: %w", err)
	}
	if !exists {
		return errors.Join(errSkipAutoMerge, autoMergeSkip("not_scheduled"), errors.New("pull request doesn't exist"))
	}
	span.SetAttributes(attribute.Int64("actor_id", scheduledPRM.DoerID), attribute.String("merge_style", string(scheduledPRM.MergeStyle)))

	if err = pr.LoadBaseRepo(ctx); err != nil {
		return fmt.Errorf("failed to load base repo: %w", err)
	}
	if err = pr.LoadHeadRepo(ctx); err != nil {
		return fmt.Errorf("failed to load head repo: %w", err)
	}

	// check the sha is the same as pull request head commit id
	baseGitRepo, err := git.OpenRepository(ctx, pr.BaseRepo)
	if err != nil {
		return fmt.Errorf("failed to open base git repo: %w", err)
	}
	defer baseGitRepo.Close()

	headCommitID, err := baseGitRepo.GetRefCommitID(ctx, pr.GetGitHeadRefName())
	if err != nil {
		return fmt.Errorf("failed to get ref commit ID: %w", err)
	}
	span.SetAttributes(attribute.String("head_sha", headCommitID))
	if headCommitID != expectedHeadCommitID {
		return errors.Join(errSkipAutoMerge, autoMergeSkip("head_changed"), errors.New("head commit ID changed"))
	}

	// Get all checks for this pr
	// We get the latest sha commit hash again to handle the case where the check of a previous push
	// did not succeed or was not finished yet.

	switch pr.Flow {
	case issues_model.PullRequestFlowGithub:
		headBranchExist := pr.HeadRepo != nil
		if headBranchExist {
			headBranchExist, _ = git_model.IsBranchExist(ctx, pr.HeadRepo.ID, pr.HeadBranch)
		}
		if !headBranchExist {
			return errors.Join(errSkipAutoMerge, autoMergeSkip("head_missing"), errors.New("head branch does not exist"))
		}
	case issues_model.PullRequestFlowAGit:
		headBranchExist := git.IsReferenceExist(ctx, pr.BaseRepo, pr.GetGitHeadRefName())
		if !headBranchExist {
			return errors.Join(errSkipAutoMerge, autoMergeSkip("head_missing"), errors.New("head branch (agit) does not exist"))
		}
	default:
		return errors.Join(errSkipAutoMerge, autoMergeSkip("unsupported_flow"), errors.New("unsupported pull request git flow type"))
	}

	// Check if all checks succeeded
	pass, err := pull_service.IsPullCommitStatusPass(ctx, pr)
	if err != nil {
		return fmt.Errorf("failed to check pull commit status: %w", err)
	}
	span.SetAttributes(attribute.Bool("required_status_checks_passed", pass))
	if !pass {
		return errors.Join(errSkipAutoMerge, autoMergeSkip("status_checks"), errors.New("unsuccessful status checks"))
	}

	// Merge if all checks succeeded
	_, doer, err := user_model.GetPossibleUserByID(ctx, scheduledPRM.DoerID)
	if err != nil {
		return fmt.Errorf("failed to get scheduled user[%d]: %w", scheduledPRM.DoerID, err)
	}

	perm, err := access_model.GetDoerRepoPermission(ctx, pr.BaseRepo, doer)
	if err != nil {
		return fmt.Errorf("failed to get doer repo permission: %w", err)
	}

	if err := pull_service.CheckPullMergeable(ctx, doer, &perm, pr, pull_service.MergeCheckTypeGeneral, scheduledPRM.MergeStyle, false); err != nil {
		return errors.Join(errSkipAutoMerge, autoMergeSkip("merge_check"), errors.New("pull request is not mergeable"))
	}

	// although expectedHeadCommitID is checked before, we should pass it to the Merge function to
	// make it be checked again in case the head commit id changed after the previous check.
	if err := pull_service.Merge(ctx, pr.ID, doer, scheduledPRM.MergeStyle, expectedHeadCommitID, scheduledPRM.Message, true); err != nil {
		if pull_service.IsErrSHADoesNotMatch(err) {
			return errors.Join(errSkipAutoMerge, autoMergeSkip("head_changed"), err)
		}
		// FIXME: if merge failed, we should display some error message to the pull request page, or retry later.
		// The resolution is add a new column on automerge table named `error_message` to store the error message and displayed
		// on the pull request page. But this should not be finished in a bug fix PR which will be backport to release branch.
		return fmt.Errorf("failed to merge PR:%d: %w", pr.ID, err)
	}

	// the PR has been merged, so no error should be returned after this point
	{
		deleteBranchAfterMerge, err := pull_service.ShouldDeleteBranchAfterMerge(ctx, &scheduledPRM.DeleteBranchAfterMerge, pr.BaseRepo, pr)
		if err != nil {
			log.Error("ShouldDeleteBranchAfterMerge: %v", err)
			failSpan(span, err)
		} else if deleteBranchAfterMerge {
			if err = repo_service.DeleteBranchAfterMerge(ctx, doer, pr.ID, nil); err != nil {
				log.Error("DeleteBranchAfterMerge: %v", err) // refusals are judged by the branch delete's own event
			}
		}
	}
	return nil
}
