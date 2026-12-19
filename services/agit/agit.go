// Copyright 2021 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package agit

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	git_model "gitea.dev/models/git"
	issues_model "gitea.dev/models/issues"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/git"
	"gitea.dev/modules/git/gitcmd"
	"gitea.dev/modules/log"
	"gitea.dev/modules/private"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/util"
	notify_service "gitea.dev/services/notify"
	pull_service "gitea.dev/services/pull"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

const SshInfoJson = `{"type":"agit","version":1}`

func parseAgitPushOptionValue(s string) string {
	if base64Value, ok := strings.CutPrefix(s, "{base64}"); ok {
		decoded, err := base64.StdEncoding.DecodeString(base64Value)
		return util.Iif(err == nil, string(decoded), s)
	}
	return s
}

func GetAgitBranchInfo(ctx context.Context, repoID int64, baseBranchName string) (base, topic string, err error) {
	ctx, span := tracer.Start(ctx, "agit_branch_resolve", trace.WithAttributes(
		attribute.Int64("repo_id", repoID),
		attribute.String("agit_for_branch", baseBranchName),
	))
	defer func() {
		outcome := "found"
		if errors.Is(err, util.ErrNotExist) {
			outcome = "refused_no_base"
		} else if err != nil {
			outcome = "failed"
			failSpan(span, err)
		}
		span.SetAttributes(
			attribute.String("outcome", outcome),
			attribute.String("agit_base_branch", base),
			attribute.String("agit_topic_branch", topic),
			attribute.Int64("agit_base_branch_candidates", countBaseBranchCandidates(ctx, repoID, baseBranchName)),
		)
		span.End()
	}()
	baseBranchExist, err := git_model.IsBranchExist(ctx, repoID, baseBranchName)
	if err != nil {
		return "", "", err
	}
	if baseBranchExist {
		return baseBranchName, "", nil
	}

	// try match <target-branch>/<topic-branch>
	// refs/for have been trimmed to get baseBranchName
	for p, v := range baseBranchName {
		if v != '/' {
			continue
		}

		baseBranchExist, err := git_model.IsBranchExist(ctx, repoID, baseBranchName[:p])
		if err != nil {
			return "", "", err
		}
		if baseBranchExist {
			return baseBranchName[:p], baseBranchName[p+1:], nil
		}
	}

	return "", "", util.NewNotExistErrorf("base branch does not exist")
}

type ProcReceiveOptions struct {
	OldCommitIDs []string
	NewCommitIDs []string
	RefFullNames []git.RefName

	GitPushOptions private.GitPushOptions

	Doer *user_model.User
}

// ProcReceive handle proc receive work
func ProcReceive(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository, opts *ProcReceiveOptions) (results []private.HookProcReceiveRefResult, err error) {
	results = make([]private.HookProcReceiveRefResult, 0, len(opts.OldCommitIDs))
	forcePush := opts.GitPushOptions.Bool(private.GitPushOptionForcePush)
	topicBranch := opts.GitPushOptions["topic"]
	ctx, span := tracer.Start(ctx, "agit_proc_receive", trace.WithAttributes(
		attribute.Int64("repo_id", repo.ID),
		attribute.Int64("actor_id", opts.Doer.ID),
		attribute.Int("refs_received", len(opts.OldCommitIDs)),
		attribute.Bool("agit_force_push_requested", forcePush.Value()),
		attribute.Bool("agit_topic_requested", topicBranch != ""),
	))
	refOutcomes := map[string]int64{}
	var refSpan trace.Span
	refOutcome := ""
	endRef := func() {
		if refSpan == nil {
			return
		}
		if refOutcome == "" {
			refOutcome = "failed"
			if err != nil {
				failSpan(refSpan, err)
			}
		}
		refOutcomes[refOutcome]++
		refSpan.SetAttributes(attribute.String("outcome", refOutcome))
		refSpan.End()
		refSpan, refOutcome = nil, ""
	}
	defer func() {
		endRef()
		outcome := "done"
		if err != nil {
			outcome = "failed"
			failSpan(span, err)
		}
		span.SetAttributes(
			attribute.String("outcome", outcome),
			attribute.Int64("refs_pull_created", refOutcomes["created"]),
			attribute.Int64("refs_pull_updated", refOutcomes["updated"]),
			attribute.Int64("refs_fall_through", refOutcomes["not_matched"]),
			attribute.Int64("refs_rejected", refOutcomes["rejected_delete"]+refOutcomes["rejected_no_base"]+refOutcomes["rejected_no_topic"]+refOutcomes["rejected_same_commit"]+refOutcomes["rejected_needs_force"]),
			attribute.Int64("refs_answered", int64(len(results))),
		)
		span.End()
	}()

	// some options are base64-encoded with "{base64}" prefix if they contain new lines
	// other agit push options like "issue", "reviewer" and "cc" are not supported
	title := parseAgitPushOptionValue(opts.GitPushOptions["title"])
	description := parseAgitPushOptionValue(opts.GitPushOptions["description"])

	objectFormat := git.ObjectFormatFromName(repo.ObjectFormatName)

	pusher := opts.Doer
	userName := strings.ToLower(pusher.Name)

	for i := range opts.OldCommitIDs {
		endRef()
		_, refSpan = tracer.Start(ctx, "agit_proc_receive.ref", trace.WithAttributes(
			attribute.Int64("repo_id", repo.ID),
			attribute.String("agit_ref_name", opts.RefFullNames[i].String()),
			attribute.String("new_commit_sha", opts.NewCommitIDs[i]),
			attribute.Bool("agit_force_push_requested", forcePush.Value()),
		))
		if opts.NewCommitIDs[i] == objectFormat.EmptyObjectID().String() {
			refOutcome = "rejected_delete"
			results = append(results, private.HookProcReceiveRefResult{
				OriginalRef: opts.RefFullNames[i],
				OldOID:      opts.OldCommitIDs[i],
				NewOID:      opts.NewCommitIDs[i],
				Err:         "Can't delete not exist branch",
			})
			continue
		}

		if !opts.RefFullNames[i].IsFor() {
			refOutcome = "not_matched"
			results = append(results, private.HookProcReceiveRefResult{
				IsNotMatched: true,
				OriginalRef:  opts.RefFullNames[i],
			})
			continue
		}

		baseBranchName, currentTopicBranch, err := GetAgitBranchInfo(ctx, repo.ID, opts.RefFullNames[i].ForBranchName())
		if err != nil {
			if !errors.Is(err, util.ErrNotExist) {
				return nil, fmt.Errorf("failed to get branch information. Error: %w", err)
			}
			// If branch does not exist, we can continue
			refOutcome = "rejected_no_base"
			results = append(results, private.HookProcReceiveRefResult{
				OriginalRef: opts.RefFullNames[i],
				OldOID:      opts.OldCommitIDs[i],
				NewOID:      opts.NewCommitIDs[i],
				Err:         "base-branch does not exist",
			})
			continue
		}

		refSpan.SetAttributes(attribute.String("agit_base_branch", baseBranchName), attribute.String("agit_topic_branch", util.IfZero(currentTopicBranch, topicBranch)))
		if len(topicBranch) == 0 && len(currentTopicBranch) == 0 {
			refOutcome = "rejected_no_topic"
			results = append(results, private.HookProcReceiveRefResult{
				OriginalRef: opts.RefFullNames[i],
				OldOID:      opts.OldCommitIDs[i],
				NewOID:      opts.NewCommitIDs[i],
				Err:         "topic-branch is not set",
			})
			continue
		}

		if len(currentTopicBranch) == 0 {
			currentTopicBranch = topicBranch
		}

		// because different user maybe want to use same topic,
		// So it's better to make sure the topic branch name
		// has username prefix
		var headBranch string
		if !strings.HasPrefix(currentTopicBranch, userName+"/") {
			headBranch = userName + "/" + currentTopicBranch
		} else {
			headBranch = currentTopicBranch
		}

		refSpan.SetAttributes(attribute.String("agit_head_branch", headBranch))
		pr, err := issues_model.GetUnmergedPullRequest(ctx, repo.ID, repo.ID, headBranch, baseBranchName, issues_model.PullRequestFlowAGit)
		if err != nil {
			if !issues_model.IsErrPullRequestNotExist(err) {
				return nil, fmt.Errorf("failed to get unmerged agit flow pull request in repository: %s Error: %w", repo.FullName(), err)
			}

			var commit *git.Commit
			if title == "" || description == "" {
				commit, err = gitRepo.GetCommit(ctx, opts.NewCommitIDs[i])
				if err != nil {
					return nil, fmt.Errorf("failed to get commit %s in repository: %s Error: %w", opts.NewCommitIDs[i], repo.FullName(), err)
				}
				// create a new pull request
				if title == "" {
					title = commit.MessageTitle()
				}
				if description == "" {
					description = commit.MessageBody()
				}
			}

			prIssue := &issues_model.Issue{
				RepoID:   repo.ID,
				Title:    title,
				PosterID: pusher.ID,
				Poster:   pusher,
				IsPull:   true,
				Content:  description,
			}

			pr := &issues_model.PullRequest{
				HeadRepoID:   repo.ID,
				BaseRepoID:   repo.ID,
				HeadBranch:   headBranch,
				HeadCommitID: opts.NewCommitIDs[i],
				BaseBranch:   baseBranchName,
				HeadRepo:     repo,
				BaseRepo:     repo,
				MergeBase:    "",
				Type:         issues_model.PullRequestGitea,
				Flow:         issues_model.PullRequestFlowAGit,
			}
			prOpts := &pull_service.NewPullRequestOptions{
				Repo:        repo,
				Issue:       prIssue,
				PullRequest: pr,
			}
			if err := pull_service.NewPullRequest(ctx, prOpts); err != nil {
				return nil, err
			}

			log.Trace("Pull request created: %d/%d", repo.ID, prIssue.ID)
			refOutcome = "created"
			refSpan.SetAttributes(attribute.Int64("pull_id", pr.ID), attribute.Int64("pull_base_repo_id", pr.BaseRepoID), attribute.String("pull_head_branch_stored", pr.HeadBranch))

			results = append(results, private.HookProcReceiveRefResult{
				Ref:               pr.GetGitHeadRefName(),
				OriginalRef:       opts.RefFullNames[i],
				OldOID:            objectFormat.EmptyObjectID().String(),
				NewOID:            opts.NewCommitIDs[i],
				IsCreatePR:        false, // AGit always creates a pull request so there is no point in prompting user to create one
				URL:               fmt.Sprintf("%s/pulls/%d", repo.HTMLURL(), pr.Index),
				ShouldShowMessage: setting.Git.PullRequestPushMessage && repo.AllowsPulls(ctx),
				HeadBranch:        headBranch,
			})
			continue
		}

		// update exist pull request
		refSpan.SetAttributes(attribute.Int64("pull_id", pr.ID), attribute.Int64("pull_base_repo_id", pr.BaseRepoID), attribute.String("pull_head_branch_stored", pr.HeadBranch))
		if err := pr.LoadBaseRepo(ctx); err != nil {
			return nil, fmt.Errorf("unable to load base repository for PR[%d] Error: %w", pr.ID, err)
		}

		oldCommitID, err := gitRepo.GetRefCommitID(ctx, pr.GetGitHeadRefName())
		if err != nil {
			return nil, fmt.Errorf("unable to get ref commit id in base repository for PR[%d] Error: %w", pr.ID, err)
		}

		refSpan.SetAttributes(attribute.String("old_commit_sha", oldCommitID))
		if oldCommitID == opts.NewCommitIDs[i] {
			refOutcome = "rejected_same_commit"
			results = append(results, private.HookProcReceiveRefResult{
				OriginalRef: opts.RefFullNames[i],
				OldOID:      opts.OldCommitIDs[i],
				NewOID:      opts.NewCommitIDs[i],
				Err:         "new commit is same with old commit",
			})
			continue
		}

		if !forcePush.Value() {
			output, _, err := gitcmd.NewCommand("rev-list", "--max-count=1").
				AddDynamicArguments(oldCommitID, "^"+opts.NewCommitIDs[i]).WithRepo(repo).RunStdString(ctx)
			if err != nil {
				return nil, fmt.Errorf("failed to detect force push: %w", err)
			}
			refSpan.SetAttributes(attribute.Bool("agit_old_commits_dropped", len(output) > 0))
			if len(output) > 0 {
				refOutcome = "rejected_needs_force"
				results = append(results, private.HookProcReceiveRefResult{
					OriginalRef: opts.RefFullNames[i],
					OldOID:      opts.OldCommitIDs[i],
					NewOID:      opts.NewCommitIDs[i],
					Err:         "request `force-push` push option",
				})
				continue
			}
		}

		// Store old commit ID for review staleness checking
		oldHeadCommitID := pr.HeadCommitID

		pr.HeadCommitID = opts.NewCommitIDs[i]
		if err = pull_service.UpdateRefForAgit(ctx, pr); err != nil {
			return nil, fmt.Errorf("failed to update pull ref. Error: %w", err)
		}
		if headRef, refErr := gitRepo.GetRefCommitID(ctx, pr.GetGitHeadRefName()); refErr != nil {
			failSpan(refSpan, refErr)
		} else {
			refSpan.SetAttributes(attribute.String("pull_head_ref_sha", headRef))
		}

		// Mark existing reviews as stale when PR content changes (same as regular GitHub flow)
		if oldHeadCommitID != opts.NewCommitIDs[i] {
			if err := issues_model.MarkReviewsAsStale(ctx, pr.IssueID); err != nil {
				log.Error("MarkReviewsAsStale: %v", err)
				failSpan(refSpan, err)
			}

			// Dismiss all approval reviews if protected branch rule item enabled
			pb, err := git_model.GetFirstMatchProtectedBranchRule(ctx, pr.BaseRepoID, pr.BaseBranch)
			if err != nil {
				log.Error("GetFirstMatchProtectedBranchRule: %v", err)
				failSpan(refSpan, err)
			}
			if pb != nil && pb.DismissStaleApprovals {
				if err := pull_service.DismissApprovalReviews(ctx, pusher, pr); err != nil {
					log.Error("DismissApprovalReviews: %v", err)
					failSpan(refSpan, err)
				}
			}

			// Mark reviews for the new commit as not stale
			if err := issues_model.MarkReviewsAsNotStale(ctx, pr.IssueID, opts.NewCommitIDs[i]); err != nil {
				log.Error("MarkReviewsAsNotStale: %v", err)
				failSpan(refSpan, err)
			}
		}

		pull_service.StartPullRequestCheckImmediately(ctx, pr)
		err = pr.LoadIssue(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to load pull issue. Error: %w", err)
		}

		isForcePush := forcePush.Value()
		comment, commentCreated, err := pull_service.CreatePushPullComment(ctx, pusher, pr, oldCommitID, opts.NewCommitIDs[i], isForcePush)
		if err != nil {
			log.Error("CreatePushPullComment: %v", err)
			failSpan(refSpan, err)
		} else if commentCreated {
			notify_service.PullRequestPushCommits(ctx, pusher, pr, comment)
		}
		notify_service.PullRequestSynchronized(ctx, pusher, pr, oldCommitID, opts.NewCommitIDs[i])
		refOutcome = "updated"

		results = append(results, private.HookProcReceiveRefResult{
			OldOID:            oldCommitID,
			NewOID:            opts.NewCommitIDs[i],
			Ref:               pr.GetGitHeadRefName(),
			OriginalRef:       opts.RefFullNames[i],
			IsForcePush:       isForcePush,
			IsCreatePR:        false,
			URL:               fmt.Sprintf("%s/pulls/%d", repo.HTMLURL(), pr.Index),
			ShouldShowMessage: setting.Git.PullRequestPushMessage && repo.AllowsPulls(ctx),
		})
	}

	return results, nil
}

// UserNameChanged handle user name change for agit flow pull
func UserNameChanged(ctx context.Context, user *user_model.User, newName string) (err error) {
	newName = strings.ToLower(newName)
	ctx, span := tracer.Start(ctx, "agit_head_branch_rename", trace.WithAttributes(
		attribute.Int64("user_id", user.ID),
	))
	renamed := 0
	defer func() {
		outcome := "done"
		if err != nil {
			outcome = "failed"
			failSpan(span, err)
		}
		span.SetAttributes(
			attribute.String("outcome", outcome),
			attribute.Int("agit_pulls_renamed", renamed),
			attribute.Int64("agit_pulls_new_prefix_after", countAgitPullsWithPrefix(ctx, user.ID, newName+"/")),
		)
		span.End()
	}()
	pulls, err := issues_model.GetAllUnmergedAgitPullRequestByPoster(ctx, user.ID)
	if err != nil {
		return err
	}
	span.SetAttributes(attribute.Int("agit_pulls_found", len(pulls)))

	for _, pull := range pulls {
		pull.HeadBranch = strings.TrimPrefix(pull.HeadBranch, user.LowerName+"/")
		pull.HeadBranch = newName + "/" + pull.HeadBranch
		if err = pull.UpdateCols(ctx, "head_branch"); err != nil {
			return err
		}
		renamed++
	}

	return nil
}
