// Copyright 2019 The Gitea Authors.
// All rights reserved.
// SPDX-License-Identifier: MIT

package pull

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"uuid"

	"gitea.dev/models/db"
	git_model "gitea.dev/models/git"
	issues_model "gitea.dev/models/issues"
	access_model "gitea.dev/models/perm/access"
	pull_model "gitea.dev/models/pull"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unit"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/git"
	"gitea.dev/modules/git/gitcmd"
	"gitea.dev/modules/globallock"
	"gitea.dev/modules/graceful"
	"gitea.dev/modules/gtprof"
	"gitea.dev/modules/httplib"
	"gitea.dev/modules/log"
	"gitea.dev/modules/references"
	repo_module "gitea.dev/modules/repository"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/templates/vars"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"
	issue_service "gitea.dev/services/issue"
	notify_service "gitea.dev/services/notify"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// getMergeMessage composes the message used when merging a pull request.
func getMergeMessage(ctx context.Context, baseGitRepo *git.Repository, pr *issues_model.PullRequest, mergeStyle repo_model.MergeStyle, extraVars map[string]string) (message, body string, err error) {
	if err := pr.LoadBaseRepo(ctx); err != nil {
		return "", "", err
	}
	if err := pr.LoadHeadRepo(ctx); err != nil {
		return "", "", err
	}
	if err := pr.LoadIssue(ctx); err != nil {
		return "", "", err
	}
	if err := pr.Issue.LoadPoster(ctx); err != nil {
		return "", "", err
	}
	if err := pr.Issue.LoadRepo(ctx); err != nil {
		return "", "", err
	}

	isExternalTracker := pr.BaseRepo.UnitEnabled(ctx, unit.TypeExternalTracker)
	issueReference := "#"
	if isExternalTracker {
		issueReference = "!"
	}

	reviewedOn := "Reviewed-on: " + httplib.MakeAbsoluteURL(ctx, pr.Issue.Link())
	reviewedBy := pr.GetApprovers(ctx)

	if mergeStyle != "" {
		commit, err := baseGitRepo.GetBranchCommit(ctx, pr.BaseRepo.DefaultBranch)
		if err != nil {
			return "", "", err
		}
		templateContent, err := resolveMergeMessageTemplate(ctx, baseGitRepo, commit, mergeStyle)
		if err != nil {
			return "", "", err
		}
		if templateContent != "" {
			vars := map[string]string{
				"BaseRepoOwnerName":      pr.BaseRepo.OwnerName,
				"BaseRepoName":           pr.BaseRepo.Name,
				"BaseBranch":             pr.BaseBranch,
				"HeadRepoOwnerName":      "",
				"HeadRepoName":           "",
				"HeadBranch":             pr.HeadBranch,
				"PullRequestTitle":       pr.Issue.Title,
				"PullRequestDescription": pr.Issue.Content,
				"PullRequestPosterName":  pr.Issue.Poster.Name,
				"PullRequestIndex":       strconv.FormatInt(pr.Index, 10),
				"PullRequestReference":   fmt.Sprintf("%s%d", issueReference, pr.Index),
				"ReviewedOn":             reviewedOn,
				"ReviewedBy":             reviewedBy,
			}
			if pr.HeadRepo != nil {
				vars["HeadRepoOwnerName"] = pr.HeadRepo.OwnerName
				vars["HeadRepoName"] = pr.HeadRepo.Name
			}
			maps.Copy(vars, extraVars)
			refs, err := pr.ResolveCrossReferences(ctx)
			if err == nil {
				closeIssueIndexes := make([]string, 0, len(refs))
				closeWord := "close"
				if len(setting.Repository.PullRequest.CloseKeywords) > 0 {
					closeWord = setting.Repository.PullRequest.CloseKeywords[0]
				}
				for _, ref := range refs {
					if ref.RefAction == references.XRefActionCloses {
						if err := ref.LoadIssue(ctx); err != nil {
							return "", "", err
						}
						closeIssueIndexes = append(closeIssueIndexes, fmt.Sprintf("%s %s%d", closeWord, issueReference, ref.Issue.Index))
					}
				}
				if len(closeIssueIndexes) > 0 {
					vars["ClosingIssues"] = strings.Join(closeIssueIndexes, ", ")
				} else {
					vars["ClosingIssues"] = ""
				}
			}
			message, body = expandDefaultMergeMessage(templateContent, vars)
			return message, body, nil
		}
	}

	if mergeStyle == repo_model.MergeStyleRebase {
		// for fast-forward rebase, do not amend the last commit if there is no template
		return "", "", nil
	}

	body = fmt.Sprintf("%s\n%s", reviewedOn, reviewedBy)

	// Squash merge has a different from other styles.
	if mergeStyle == repo_model.MergeStyleSquash {
		return fmt.Sprintf("%s (%s%d)", pr.Issue.Title, issueReference, pr.Issue.Index), body, nil
	}

	if pr.BaseRepoID == pr.HeadRepoID {
		return fmt.Sprintf("Merge pull request '%s' (%s%d) from %s into %s", pr.Issue.Title, issueReference, pr.Issue.Index, pr.HeadBranch, pr.BaseBranch), body, nil
	}

	if pr.HeadRepo == nil {
		return fmt.Sprintf("Merge pull request '%s' (%s%d) from <deleted>:%s into %s", pr.Issue.Title, issueReference, pr.Issue.Index, pr.HeadBranch, pr.BaseBranch), body, nil
	}

	return fmt.Sprintf("Merge pull request '%s' (%s%d) from %s:%s into %s", pr.Issue.Title, issueReference, pr.Issue.Index, pr.HeadRepo.FullName(), pr.HeadBranch, pr.BaseBranch), body, nil
}

// resolveMergeMessageTemplate returns the content of the merge message template for the given
// merge style. It first looks for a style-specific template ({STYLE}_TEMPLATE.md), and falls back
// to the generic DEFAULT_TEMPLATE.md if the style-specific one is not found.
func resolveMergeMessageTemplate(ctx context.Context, baseGitRepo *git.Repository, commit *git.Commit, mergeStyle repo_model.MergeStyle) (string, error) {
	templateFilepath := fmt.Sprintf(".gitea/default_merge_message/%s_TEMPLATE.md", strings.ToUpper(string(mergeStyle)))
	templateContent, err := commit.GetFileContent(ctx, baseGitRepo, templateFilepath, setting.Repository.PullRequest.DefaultMergeMessageSize)
	if err == nil {
		return templateContent, nil
	}
	if !git.IsErrNotExist(err) {
		return "", err
	}
	templateContent, err = commit.GetFileContent(ctx, baseGitRepo, ".gitea/default_merge_message/DEFAULT_TEMPLATE.md", setting.Repository.PullRequest.DefaultMergeMessageSize)
	if err == nil || git.IsErrNotExist(err) {
		return templateContent, nil
	}
	return "", err
}

func expandDefaultMergeMessage(template string, varsMap map[string]string) (message, body string) {
	message = strings.TrimSpace(template)
	if splits := strings.SplitN(message, "\n", 2); len(splits) == 2 {
		message = splits[0]
		body = strings.TrimSpace(splits[1])
	}
	return vars.ExpandShellLike(message, varsMap), vars.ExpandShellLike(body, varsMap)
}

// GetDefaultMergeMessage returns default message used when merging pull request
func GetDefaultMergeMessage(ctx context.Context, baseGitRepo *git.Repository, pr *issues_model.PullRequest, mergeStyle repo_model.MergeStyle) (message, body string, err error) {
	return getMergeMessage(ctx, baseGitRepo, pr, mergeStyle, nil)
}

func AddCommitMessageTailer(message, tailerKey, tailerValue string) string {
	tailerLine := tailerKey + ": " + tailerValue
	message = strings.ReplaceAll(message, "\r\n", "\n")
	message = strings.ReplaceAll(message, "\r", "\n")
	if strings.Contains(message, "\n"+tailerLine+"\n") || strings.HasSuffix(message, "\n"+tailerLine) {
		return message
	}

	if !strings.HasSuffix(message, "\n") {
		message += "\n"
	}
	pos1 := strings.LastIndexByte(message[:len(message)-1], '\n')
	pos2 := -1
	if pos1 != -1 {
		pos2 = strings.IndexByte(message[pos1:], ':')
		if pos2 != -1 {
			pos2 += pos1
		}
	}
	var lastLineKey string
	if pos1 != -1 && pos2 != -1 {
		lastLineKey = message[pos1+1 : pos2]
	}

	isLikelyTailerLine := lastLineKey != "" && unicode.IsUpper(rune(lastLineKey[0])) && strings.Contains(message, "-")
	for i := 0; isLikelyTailerLine && i < len(lastLineKey); i++ {
		r := rune(lastLineKey[i])
		isLikelyTailerLine = unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-'
	}
	if !strings.HasSuffix(message, "\n\n") && !isLikelyTailerLine {
		message += "\n"
	}
	return message + tailerLine
}

// ErrInvalidMergeStyle represents an error if merging with disabled merge strategy
type ErrInvalidMergeStyle struct {
	ID    int64
	Style repo_model.MergeStyle
}

// IsErrInvalidMergeStyle checks if an error is a ErrInvalidMergeStyle.
func IsErrInvalidMergeStyle(err error) bool {
	_, ok := err.(ErrInvalidMergeStyle)
	return ok
}

func (err ErrInvalidMergeStyle) Error() string {
	return fmt.Sprintf("merge strategy is not allowed or is invalid [repo_id: %d, strategy: %s]",
		err.ID, err.Style)
}

func (err ErrInvalidMergeStyle) Unwrap() error {
	return util.ErrInvalidArgument
}

func addTestPullRequestTaskAfterWebOperation(ctx context.Context, pr *issues_model.PullRequest, doer *user_model.User) {
	// This is a duplicated call to AddTestPullRequestTask (it will also be called by the post-receive hook, via a push queue).
	// This call will do some operations (push to base repo, sync commit divergence, add PR conflict check queue task, etc)
	// immediately instead of waiting for the "push queue"'s task. The code is from https://github.com/go-gitea/gitea/pull/7082.
	// But it's really questionable whether it's worth to do it ahead without waiting for the "push queue" task to run.
	// TODO: DUPLICATE-PR-TASK: maybe can try to remove this in 1.26 to see if there is any issue.
	go AddTestPullRequestTask(TestPullRequestOptions{
		CausedBy:    trace.SpanContextFromContext(ctx),
		RepoID:      pr.BaseRepoID,
		Doer:        doer,
		Branch:      pr.BaseBranch,
		IsSync:      false,
		IsForcePush: false,
		OldCommitID: "",
		NewCommitID: "",
	})
}

func recordMergeIntent(ctx context.Context, pr *issues_model.PullRequest, doer *user_model.User, commitID string, wasAutoMerged bool) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		pr.MergedUnix = timeutil.TimeStampNow()
		pr.MergedCommitID = commitID
		pr.MergerID = doer.ID
		_, err := db.GetEngine(ctx).ID(pr.ID).Cols("merged_unix", "merged_commit_id", "merger_id").Update(pr)
		if err != nil {
			return err
		}
		if wasAutoMerged {
			hasScheduledMerge, scheduledMerge, err := pull_model.GetScheduledMergeByPullID(ctx, pr.ID)
			if err != nil {
				return err
			}
			if hasScheduledMerge {
				scheduledMerge.MergedCommitID = commitID
				_, err := db.GetEngine(ctx).ID(scheduledMerge.ID).Cols("merged_commit_id").Update(scheduledMerge)
				if err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// clearMergeIntent reverts recordMergeIntent after the merged commit failed to reach the base repo
func clearMergeIntent(ctx context.Context, pr *issues_model.PullRequest) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		pr.MergedUnix, pr.MergedCommitID, pr.MergerID = 0, "", 0
		if _, err := db.GetEngine(ctx).NoAutoTime().ID(pr.ID).Cols("merged_unix", "merged_commit_id", "merger_id").Update(pr); err != nil {
			return err
		}
		_, err := db.GetEngine(ctx).Where("pull_id=?", pr.ID).Cols("merged_commit_id").Update(&pull_model.AutoMerge{})
		return err
	})
}

func hasPullRequestCommitBeenMerged(ctx context.Context, pr *issues_model.PullRequest) (bool, error) {
	if pr.MergedCommitID == "" {
		return false, nil
	}
	if err := pr.LoadBaseRepo(ctx); err != nil {
		return false, err
	}
	// the recorded commit is missing from the base repo if the push never succeeded, then it is not merged
	return git.IsCommitInBranch(ctx, pr.BaseRepo, pr.MergedCommitID, pr.BaseBranch)
}

// Merge merges pull request to base repository.
// Caller should check PR is ready to be merged (review and status checks)
func Merge(outerCtx context.Context, prID int64, doer *user_model.User, mergeStyle repo_model.MergeStyle, expectedHeadCommitID, message string, wasAutoMerged bool) (err error) {
	outerCtx, mergeSpan := tracer.Start(outerCtx, "pull_merge_perform", trace.WithAttributes(
		attribute.Int64("pull_id", prID),
		attribute.Int64("actor_id", doer.ID),
		attribute.String("merge_style", string(mergeStyle)),
		attribute.String("expected_head_sha", expectedHeadCommitID),
		attribute.Bool("was_auto_merged", wasAutoMerged),
	))
	outcome := "failed"
	defer func() {
		mergeSpan.SetAttributes(attribute.String("outcome", outcome))
		if err != nil && outcome == "failed" {
			failSpan(mergeSpan, err)
		}
		mergeSpan.End()
	}()
	outerCtxId := uuid.NewV4().String()

	_, outerSpan := gtprof.GetTracer().Start(outerCtx, gtprof.TraceSpanContext) // logika: ignore[dynamic-span-name] -- Gitea's built-in gtprof profiler, not OpenTelemetry
	outerSpan.SetAttributeString("context.trace-id", outerCtxId)                // this attribute is only used internally for debugging purpose
	defer outerSpan.End()

	// TODO: in the future, the contexts from graceful.GetManager() should be wrapped with gtprof tracing, refactor the code to framework-level support
	ctx := trace.ContextWithSpan(graceful.GetManager().HammerContext(), mergeSpan) // don't abort the git operation even if the user's request is canceled

	ctx, span := gtprof.GetTracer().Start(ctx, gtprof.TraceSpanContext) // logika: ignore[dynamic-span-name] -- Gitea's built-in gtprof profiler, not OpenTelemetry
	span.SetAttributeString(gtprof.TraceAttrGeneralName, "merge-pull-request")
	span.SetAttributeString(gtprof.TraceAttrGeneralDesc, fmt.Sprintf("merge pull request %d with merge style %s", prID, mergeStyle))
	span.SetAttributeString("context.trace-id-outer", outerCtxId) // this attribute is only used internally for debugging purpose
	defer span.End()

	err = globallock.LockAndDo(ctx, getPullWorkingLockKey(prID), func(ctx context.Context) error {
		pr, err := issues_model.GetPullRequestByID(ctx, prID)
		if err != nil {
			return err
		}
		mergeSpan.SetAttributes(
			attribute.Int64("repo_id", pr.BaseRepoID),
			attribute.Bool("pr_has_merged_before", pr.HasMerged),
			attribute.String("base_branch", pr.BaseBranch),
		)
		if err := pr.LoadBaseRepo(ctx); err != nil {
			return fmt.Errorf("unable to load base repo: %w", err)
		} else if err := pr.LoadHeadRepo(ctx); err != nil {
			return fmt.Errorf("unable to load head repo: %w", err)
		} else if err := pr.LoadIssue(ctx); err != nil {
			return fmt.Errorf("unable to load issue: %w", err)
		}

		prConfig := pr.BaseRepo.MustGetUnit(ctx, unit.TypePullRequests).PullRequestsConfig()
		mergeSpan.SetAttributes(attribute.StringSlice("merge_styles_allowed", allowedMergeStyles(prConfig)))

		// Check if merge style is correct and allowed
		if !prConfig.IsMergeStyleAllowed(mergeStyle) {
			outcome = "refused_style_not_allowed"
			return ErrInvalidMergeStyle{ID: pr.BaseRepo.ID, Style: mergeStyle}
		}

		hasCommitBeenMerged, err := hasPullRequestCommitBeenMerged(ctx, pr)
		if err != nil {
			return err
		}
		mergeSpan.SetAttributes(attribute.Bool("recorded_merge_in_base", hasCommitBeenMerged))

		if !hasCommitBeenMerged {
			_, err = doMergeAndPush(ctx, pr, doer, mergeStyle, message, mergeAndPushOptions{
				expectedHeadCommitID: expectedHeadCommitID,
				onMergedIntoTempBase: func(commitID string) error {
					return recordMergeIntent(ctx, pr, doer, commitID, wasAutoMerged)
				},
			})
			if err != nil {
				// clear the intent only if the commit verifiably didn't reach the base branch
				if merged, checkErr := hasPullRequestCommitBeenMerged(ctx, pr); checkErr == nil && !merged && pr.MergedCommitID != "" {
					if clearErr := clearMergeIntent(ctx, pr); clearErr != nil {
						log.Error("Unable to clear merge intent of %-v: %v", pr, clearErr)
						failSpan(mergeSpan, clearErr)
					}
				} else if checkErr != nil {
					failSpan(mergeSpan, checkErr)
				}
				outcome = mergeRefusalOutcome(err)
				return err
			}
		}

		_, err = MarkAsMerged(ctx, pr, pr.MergedCommitID, pr.MergedUnix, doer, pr.Status)
		if err != nil {
			return err
		}

		return err
	})
	if err != nil {
		return err
	}

	pr, err := issues_model.GetPullRequestByID(ctx, prID)
	if err != nil {
		return err
	}
	mergeSpan.SetAttributes(
		attribute.Bool("pr_has_merged_after", pr.HasMerged),
		attribute.String("merged_commit_sha_after", pr.MergedCommitID),
		attribute.Int64("merger_id_after", pr.MergerID),
	)
	if err := pr.LoadBaseRepo(ctx); err == nil {
		if sha, err := git.GetFullCommitID(ctx, pr.BaseRepo, git.BranchPrefix+pr.BaseBranch); err == nil {
			mergeSpan.SetAttributes(attribute.String("base_branch_sha_after", sha))
		} else {
			failSpan(mergeSpan, err)
		}
	} else {
		failSpan(mergeSpan, err)
	}
	outcome = "done"
	addTestPullRequestTaskAfterWebOperation(ctx, pr, doer) // keep the same behavior as old code: always call AddTestPullRequestTask
	return nil
}

// mergeRefusalOutcome names the refusals a merge answers for the user to resolve; anything else failed
func mergeRefusalOutcome(err error) string {
	switch {
	case IsErrMergeConflicts(err):
		return "refused_conflicts"
	case IsErrMergeUnrelatedHistories(err):
		return "refused_unrelated_histories"
	case IsErrMergeDivergingFastForwardOnly(err):
		return "refused_ff_diverging"
	case IsErrRebaseConflicts(err):
		return "refused_rebase_conflicts"
	case IsErrSHADoesNotMatch(err):
		return "refused_head_changed"
	case git.IsErrPushOutOfDate(err):
		return "refused_base_changed"
	case git.IsErrPushRejected(err):
		return "refused_push_rejected"
	}
	return "failed"
}

func markAsMergedPostProcess(ctx context.Context, prID int64, doer *user_model.User, wasAutoMerged bool) error {
	// reload pull request because it has been updated by post receive hook
	pr, err := issues_model.GetPullRequestByID(ctx, prID)
	if err != nil {
		return err
	}

	if err := pr.LoadIssue(ctx); err != nil {
		log.Error("LoadIssue %-v: %v", pr, err)
		failSpan(trace.SpanFromContext(ctx), err)
	}

	if err := pr.Issue.LoadRepo(ctx); err != nil {
		log.Error("pr.Issue.LoadRepo %-v: %v", pr, err)
		failSpan(trace.SpanFromContext(ctx), err)
	}
	if err := pr.Issue.Repo.LoadOwner(ctx); err != nil {
		log.Error("LoadOwner for %-v: %v", pr, err)
		failSpan(trace.SpanFromContext(ctx), err)
	}

	if wasAutoMerged {
		notify_service.AutoMergePullRequest(ctx, doer, pr)
	} else {
		notify_service.MergePullRequest(ctx, doer, pr)
	}

	// Reset cached commit count
	git.RemoveCommitsCountCache(pr.Issue.Repo, git.RefNameFromBranch(pr.BaseBranch))
	return handleCloseCrossReferences(ctx, pr, doer)
}

func handleCloseCrossReferences(ctx context.Context, pr *issues_model.PullRequest, doer *user_model.User) error {
	// Resolve cross-references
	refs, err := pr.ResolveCrossReferences(ctx)
	if err != nil {
		log.Error("ResolveCrossReferences: %v", err)
		failSpan(trace.SpanFromContext(ctx), err)
		return nil
	}
	closed, reopened := 0, 0
	defer func() {
		trace.SpanFromContext(ctx).SetAttributes(attribute.Int("xref_issues_found", len(refs)), attribute.Int("xref_issues_closed", closed), attribute.Int("xref_issues_reopened", reopened))
	}()

	for _, ref := range refs {
		if err = ref.LoadIssue(ctx); err != nil {
			return err
		}
		if err = ref.Issue.LoadRepo(ctx); err != nil {
			return err
		}
		if ref.RefAction == references.XRefActionCloses && !ref.Issue.IsClosed {
			if err = issue_service.CloseIssue(ctx, ref.Issue, doer, pr.MergedCommitID); err != nil {
				// Allow ErrDependenciesLeft
				if !issues_model.IsErrDependenciesLeft(err) {
					return err
				}
			} else {
				closed++
			}
		} else if ref.RefAction == references.XRefActionReopens && ref.Issue.IsClosed {
			if err = issue_service.ReopenIssue(ctx, ref.Issue, doer, pr.MergedCommitID); err != nil {
				return err
			}
			reopened++
		}
	}
	return nil
}

type mergeAndPushOptions struct {
	expectedHeadCommitID string
	onMergedIntoTempBase func(commitID string) error
}

// doMergeAndPush performs the merge operation without changing any pull information in database and pushes it up to the base repository
func doMergeAndPush(ctx context.Context, pr *issues_model.PullRequest, doer *user_model.User, mergeStyle repo_model.MergeStyle, message string, opts mergeAndPushOptions) (string, error) { //nolint:unparam // non-error result is never used
	// Clone base repo.
	mergeCtx, cancel, err := createTemporaryRepoForMerge(ctx, pr, doer, opts.expectedHeadCommitID)
	if err != nil {
		return "", err
	}
	defer cancel()

	// Merge commits.
	switch mergeStyle {
	case repo_model.MergeStyleMerge:
		if err := doMergeStyleMerge(mergeCtx, message); err != nil {
			return "", err
		}
	case repo_model.MergeStyleRebase, repo_model.MergeStyleRebaseMerge:
		if err := doMergeStyleRebase(mergeCtx, mergeStyle, message); err != nil {
			return "", err
		}
	case repo_model.MergeStyleSquash:
		if err := doMergeStyleSquash(mergeCtx, message); err != nil {
			return "", err
		}
	case repo_model.MergeStyleFastForwardOnly:
		if err := doMergeStyleFastForwardOnly(mergeCtx); err != nil {
			return "", err
		}
	default:
		return "", ErrInvalidMergeStyle{ID: pr.BaseRepo.ID, Style: mergeStyle}
	}

	// OK we should cache our current head and origin/headbranch
	mergeHeadSHA, err := git.GetFullCommitID(ctx, mergeCtx.tmpRepo, "HEAD")
	if err != nil {
		return "", fmt.Errorf("failed to get full commit id for HEAD: %w", err)
	}
	mergeBaseSHA, err := git.GetFullCommitID(ctx, mergeCtx.tmpRepo, "original_"+tmpRepoBaseBranch)
	if err != nil {
		return "", fmt.Errorf("failed to get full commit id for origin/%s: %w", pr.BaseBranch, err)
	}
	mergeCommitID, err := git.GetFullCommitID(ctx, mergeCtx.tmpRepo, tmpRepoBaseBranch)
	if err != nil {
		return "", fmt.Errorf("failed to get full commit id for the new merge: %w", err)
	}
	span := trace.SpanFromContext(ctx)
	span.SetAttributes(attribute.String("base_sha_before", mergeBaseSHA), attribute.String("base_sha_after", mergeCommitID))
	if headSHA, err := git.GetFullCommitID(ctx, mergeCtx.tmpRepo, tmpRepoTrackingBranch); err == nil {
		span.SetAttributes(attribute.String("head_sha", headSHA))
	} else {
		failSpan(span, err)
	}

	// Now it's questionable about where this should go - either after or before the push
	// I think in the interests of data safety - failures to push to the lfs should prevent
	// the merge as you can always remerge.
	if setting.LFS.StartServer {
		if err := LFSPush(ctx, mergeCtx.tmpBasePath, mergeCtx.tmpRepo, mergeHeadSHA, mergeBaseSHA, pr); err != nil {
			return "", err
		}
	}

	var headUser *user_model.User
	err = pr.HeadRepo.LoadOwner(ctx)
	if err != nil {
		if !user_model.IsErrUserNotExist(err) {
			log.Error("Can't find user: %d for head repository in %-v: %v", pr.HeadRepo.OwnerID, pr, err)
			return "", err
		}
		log.Warn("Can't find user: %d for head repository in %-v - defaulting to doer: %s - %v", pr.HeadRepo.OwnerID, pr, doer.Name, err)
		span.SetAttributes(attribute.Bool("head_owner_missing", true))
		headUser = doer
	} else {
		headUser = pr.HeadRepo.Owner
	}

	if opts.onMergedIntoTempBase != nil {
		if err := opts.onMergedIntoTempBase(mergeCommitID); err != nil {
			return "", err
		}
	}

	mergeCtx.env = repo_module.FullPushingEnvironment(
		headUser,
		doer,
		pr.BaseRepo,
		pr.BaseRepo.Name,
		pr.ID,
		pr.Index,
	)
	pushCmd := gitcmd.NewCommand("push", "origin").AddDynamicArguments(tmpRepoBaseBranch + ":" + git.BranchPrefix + pr.BaseBranch)

	// Push back to upstream.
	// This cause an api call to "/api/internal/hook/post-receive/...",
	// If it's merge, all db transaction and operations should be there but not here to prevent deadlock.
	if err := mergeCtx.PrepareGitCmd(pushCmd).RunWithStderr(ctx); err != nil {
		if strings.Contains(err.Stderr(), "non-fast-forward") {
			return "", &git.ErrPushOutOfDate{
				StdOut: mergeCtx.outbuf.String(),
				StdErr: err.Stderr(),
				Err:    err,
			}
		} else if strings.Contains(err.Stderr(), "! [remote rejected]") {
			err := &git.ErrPushRejected{
				StdOut: mergeCtx.outbuf.String(),
				StdErr: err.Stderr(),
				Err:    err,
			}
			err.GenerateMessage()
			return "", err
		}
		return "", fmt.Errorf("git push: %s", err.Stderr())
	}
	mergeCtx.outbuf.Reset()
	return mergeCommitID, nil
}

func commitAndSignNoAuthor(ctx *mergeContext, message string) error {
	cmdCommit := gitcmd.NewCommand("commit")
	if err := git.AddObjectMessageArgument(cmdCommit, git.ObjectCommit, message); err != nil {
		return err
	}
	addCommitSigningOptions(cmdCommit, ctx.signKey)
	if err := ctx.PrepareGitCmd(cmdCommit).RunWithStderr(ctx); err != nil {
		return fmt.Errorf("git commit %v: %w\n%s", ctx.pr, err, ctx.outbuf.String())
	}
	return nil
}

func addCommitSigningOptions(cmd *gitcmd.Command, signKey *git.SigningKey) {
	if signKey == nil {
		cmd.AddArguments("--no-gpg-sign")
		return
	}
	if signKey.Format != "" {
		cmd.AddConfig("gpg.format", signKey.Format)
	}
	cmd.AddOptionFormat("--gpg-sign=%s", signKey.KeyID)
}

// ErrMergeConflicts represents an error if merging fails with a conflict
type ErrMergeConflicts struct {
	Style  repo_model.MergeStyle
	StdOut string
	StdErr string
	Err    error
}

// IsErrMergeConflicts checks if an error is a ErrMergeConflicts.
func IsErrMergeConflicts(err error) bool {
	_, ok := err.(ErrMergeConflicts)
	return ok
}

func (err ErrMergeConflicts) Error() string {
	return fmt.Sprintf("Merge Conflict Error: %v: %s\n%s", err.Err, err.StdErr, err.StdOut)
}

// ErrMergeUnrelatedHistories represents an error if merging fails due to unrelated histories
type ErrMergeUnrelatedHistories struct {
	Style  repo_model.MergeStyle
	StdOut string
	StdErr string
	Err    error
}

// IsErrMergeUnrelatedHistories checks if an error is a ErrMergeUnrelatedHistories.
func IsErrMergeUnrelatedHistories(err error) bool {
	_, ok := err.(ErrMergeUnrelatedHistories)
	return ok
}

func (err ErrMergeUnrelatedHistories) Error() string {
	return fmt.Sprintf("Merge UnrelatedHistories Error: %v: %s\n%s", err.Err, err.StdErr, err.StdOut)
}

// ErrMergeDivergingFastForwardOnly represents an error if a fast-forward-only merge fails because the branches diverge
type ErrMergeDivergingFastForwardOnly struct {
	StdOut string
	StdErr string
	Err    error
}

// IsErrMergeDivergingFastForwardOnly checks if an error is a ErrMergeDivergingFastForwardOnly.
func IsErrMergeDivergingFastForwardOnly(err error) bool {
	_, ok := err.(ErrMergeDivergingFastForwardOnly)
	return ok
}

func (err ErrMergeDivergingFastForwardOnly) Error() string {
	return fmt.Sprintf("Merge DivergingFastForwardOnly Error: %v: %s\n%s", err.Err, err.StdErr, err.StdOut)
}

func runMergeCommand(ctx *mergeContext, mergeStyle repo_model.MergeStyle, cmd *gitcmd.Command) error {
	if err := ctx.PrepareGitCmd(cmd).RunWithStderr(ctx); err != nil {
		// Merge will leave a MERGE_HEAD file in the .git folder if there is a conflict
		if _, statErr := os.Stat(filepath.Join(ctx.tmpBasePath, ".git", "MERGE_HEAD")); statErr == nil {
			// We have a merge conflict error
			log.Debug("MergeConflict %-v: %v\n%s\n%s", ctx.pr, err, ctx.outbuf.String(), err.Stderr())
			return ErrMergeConflicts{
				Style:  mergeStyle,
				StdOut: ctx.outbuf.String(),
				StdErr: err.Stderr(),
				Err:    err,
			}
		} else if strings.Contains(err.Stderr(), "refusing to merge unrelated histories") {
			log.Debug("MergeUnrelatedHistories %-v: %v\n%s\n%s", ctx.pr, err, ctx.outbuf.String(), err.Stderr())
			return ErrMergeUnrelatedHistories{
				Style:  mergeStyle,
				StdOut: ctx.outbuf.String(),
				StdErr: err.Stderr(),
				Err:    err,
			}
		} else if mergeStyle == repo_model.MergeStyleFastForwardOnly && strings.Contains(err.Stderr(), "Not possible to fast-forward, aborting") {
			log.Debug("MergeDivergingFastForwardOnly %-v: %v\n%s\n%s", ctx.pr, err, ctx.outbuf.String(), err.Stderr())
			return ErrMergeDivergingFastForwardOnly{
				StdOut: ctx.outbuf.String(),
				StdErr: err.Stderr(),
				Err:    err,
			}
		}
		log.Error("git merge %-v: %v\n%s\n%s", ctx.pr, err, ctx.outbuf.String(), err.Stderr())
		return fmt.Errorf("git merge %v: %w\n%s\n%s", ctx.pr, err, ctx.outbuf.String(), err.Stderr())
	}
	ctx.outbuf.Reset()
	return nil
}

var escapedSymbols = regexp.MustCompile(`([*[?! \\])`)

// IsUserAllowedToMerge check if user is allowed to merge PR with given permissions and branch protections
func IsUserAllowedToMerge(ctx context.Context, pr *issues_model.PullRequest, p access_model.Permission, user *user_model.User) (bool, error) {
	return isUserAllowedToMergeInRepoBranch(ctx, pr.BaseRepoID, pr.BaseBranch, p, user)
}

func isUserAllowedToMergeInRepoBranch(ctx context.Context, repoID int64, branch string, p access_model.Permission, user *user_model.User) (bool, error) {
	if user == nil {
		return false, nil
	}

	pb, err := git_model.GetFirstMatchProtectedBranchRule(ctx, repoID, branch)
	if err != nil {
		return false, err
	}

	if (p.CanWrite(unit.TypeCode) && pb == nil) || (pb != nil && git_model.IsUserMergeWhitelisted(ctx, pb, user.ID, p)) {
		return true, nil
	}

	return false, nil
}

// CheckPullBranchProtections checks whether the PR is ready to be merged (reviews and status checks)
func CheckPullBranchProtections(ctx context.Context, pr *issues_model.PullRequest, skipProtectedFilesCheck bool) (err error) {
	ctx, span := tracer.Start(ctx, "pull_protection_check", trace.WithAttributes(
		attribute.Int64("pull_id", pr.ID),
		attribute.Int64("repo_id", pr.BaseRepoID),
		attribute.String("base_branch", pr.BaseBranch),
		attribute.Bool("skip_protected_files_check", skipProtectedFilesCheck),
	))
	defer func() {
		if err != nil && !errors.Is(err, ErrNotReadyToMerge) {
			failSpan(span, err)
		}
		span.End()
	}()
	if err = pr.LoadBaseRepo(ctx); err != nil {
		return fmt.Errorf("LoadBaseRepo: %w", err)
	}

	pb, err := git_model.GetFirstMatchProtectedBranchRule(ctx, pr.BaseRepoID, pr.BaseBranch)
	if err != nil {
		return fmt.Errorf("LoadProtectedBranch: %v", err)
	}
	span.SetAttributes(attribute.Int64("protected_branch_rule_id", ruleIDOf(pb)))
	blocked := ""
	defer func() { span.SetAttributes(attribute.String("protection_blocked_by", blocked)) }()
	if pb == nil {
		return nil
	}
	span.SetAttributes(
		attribute.Bool("rule_status_check_enabled", pb.EnableStatusCheck),
		attribute.StringSlice("required_status_contexts", pb.StatusCheckContexts),
		attribute.Int64("required_approvals", pb.RequiredApprovals),
		attribute.Int64("approvals_counted", issues_model.GetGrantedApprovalsCount(ctx, pb, pr)),
	)

	isPass, err := IsPullCommitStatusPass(ctx, pr)
	if err != nil {
		return err
	}
	span.SetAttributes(attribute.Bool("required_status_checks_passed", isPass))
	if !isPass {
		blocked = "status_checks"
		return util.ErrorWrap(ErrNotReadyToMerge, "Not all required status checks successful")
	}

	if !issues_model.HasEnoughApprovals(ctx, pb, pr) {
		blocked = "approvals"
		return util.ErrorWrap(ErrNotReadyToMerge, "Does not have enough approvals")
	}
	if issues_model.MergeBlockedByRejectedReview(ctx, pb, pr) {
		blocked = "rejected_review"
		return util.ErrorWrap(ErrNotReadyToMerge, "There are requested changes")
	}
	if issues_model.MergeBlockedByOfficialReviewRequests(ctx, pb, pr) {
		blocked = "review_requests"
		return util.ErrorWrap(ErrNotReadyToMerge, "There are official review requests")
	}

	span.SetAttributes(attribute.Bool("rule_blocks_outdated_branch", pb.BlockOnOutdatedBranch), attribute.Int("head_commits_behind", pr.CommitsBehind))
	if issues_model.MergeBlockedByOutdatedBranch(pb, pr) {
		blocked = "outdated_branch"
		return util.ErrorWrap(ErrNotReadyToMerge, "The head branch is behind the base branch")
	}

	if !issue_service.HasAllRequiredCodeownerReviews(ctx, pb, pr) {
		blocked = "codeowner_reviews"
		return util.ErrorWrap(ErrNotReadyToMerge, "There are missing code owner reviews")
	}

	if skipProtectedFilesCheck {
		return nil
	}

	span.SetAttributes(attribute.Int("protected_files_changed", len(pr.ChangedProtectedFiles)))
	if pb.MergeBlockedByProtectedFiles(pr.ChangedProtectedFiles) {
		blocked = "protected_files"
		return util.ErrorWrap(ErrNotReadyToMerge, "Changed protected files")
	}

	return nil
}

// MergedManually mark pr as merged manually
func MergedManually(ctx context.Context, pr *issues_model.PullRequest, doer *user_model.User, baseGitRepo *git.Repository, mergeCommitRef string) (err error) {
	ctx, span := tracer.Start(ctx, "pull_merge_manual", trace.WithAttributes(
		attribute.Int64("pull_id", pr.ID),
		attribute.Int64("repo_id", pr.BaseRepoID),
		attribute.Int64("actor_id", doer.ID),
		attribute.String("merge_commit_requested", mergeCommitRef),
	))
	outcome := "failed"
	defer func() {
		span.SetAttributes(attribute.String("outcome", outcome))
		if err != nil && outcome == "failed" {
			failSpan(span, err)
		}
		span.End()
	}()
	return globallock.LockAndDo(ctx, getPullWorkingLockKey(pr.ID), func(ctx context.Context) error {
		if err := pr.LoadBaseRepo(ctx); err != nil {
			return err
		}
		prUnit, err := pr.BaseRepo.GetUnit(ctx, unit.TypePullRequests)
		if err != nil {
			return err
		}
		prConfig := prUnit.PullRequestsConfig()
		span.SetAttributes(attribute.StringSlice("merge_styles_allowed", allowedMergeStyles(prConfig)))

		// Check if merge style is correct and allowed
		if !prConfig.IsMergeStyleAllowed(repo_model.MergeStyleManuallyMerged) {
			outcome = "refused_style_not_allowed"
			return ErrInvalidMergeStyle{ID: pr.BaseRepo.ID, Style: repo_model.MergeStyleManuallyMerged}
		}

		commit, err := baseGitRepo.GetCommit(ctx, mergeCommitRef)
		if err != nil {
			if git.IsErrNotExist(err) {
				outcome = "refused_commit_not_found"
				return util.NewInvalidArgumentErrorf("commit not found in base repository")
			}
			return err
		}
		mergeCommitRef = commit.ID.String()
		span.SetAttributes(attribute.String("merge_commit_sha", mergeCommitRef))

		ok, err := git.IsCommitInBranch(ctx, baseGitRepo, mergeCommitRef, pr.BaseBranch)
		if err != nil {
			return err
		}
		span.SetAttributes(attribute.Bool("commit_in_base_branch", ok))
		if !ok {
			outcome = "refused_commit_not_in_base"
			return util.NewInvalidArgumentErrorf("commit not found in base branch")
		}

		_, err = MarkAsMerged(ctx, pr, mergeCommitRef, timeutil.TimeStamp(commit.Author.When.Unix()), doer, issues_model.PullRequestStatusManuallyMerged)
		if err != nil {
			return err
		}
		outcome = "done"
		return nil
	})
}

// MarkAsMerged sets a pull request to merged and closes the corresponding issue
// To make sure the pull request is marked as merged correctly, the caller uses multiple-stage operations:
//  1. Create a temp repo from base, merge the head into the temp repo, and get the merged commit ID and timestamp,
//  2. The merged commit ID and related information are stored into pull request
//  3. Push the merged commit to the base repo
//  4. Call MarkAsMerged to mark the pull request as merged and do post-processing (notification, close issues, etc)
//
// If failure occurs in step 1/2/3: the pull request is still open, the base repo is not changed, the doer can start a new merge.
// If failure occurs in step 4: the pull request can be marked as merged by the merged commit ID stored in it later.
func MarkAsMerged(ctx context.Context, pr *issues_model.PullRequest, mergedCommitID string, mergedTimeStamp timeutil.TimeStamp, merger *user_model.User, mergeStatus issues_model.PullRequestStatus) (_ bool, err error) {
	ctx, span := tracer.Start(ctx, "pull_mark_merged", trace.WithAttributes(
		attribute.Int64("pull_id", pr.ID),
		attribute.Int64("repo_id", pr.BaseRepoID),
		attribute.String("merged_commit_sha", mergedCommitID),
		attribute.Int64("actor_id", idOf(merger)),
		attribute.String("pr_status_requested", PullRequestStatusName(mergeStatus)),
		attribute.Bool("pr_has_merged_before", pr.HasMerged),
	))
	outcome := "failed"
	defer func() {
		span.SetAttributes(attribute.String("outcome", outcome))
		if outcome == "done" {
			var stored issues_model.PullRequest
			if has, errGet := db.GetEngine(ctx).ID(pr.ID).Get(&stored); errGet != nil || !has {
				failSpan(span, util.Iif(errGet != nil, errGet, error(util.ErrNotExist)))
			} else {
				span.SetAttributes(
					attribute.Bool("pr_has_merged_after", stored.HasMerged),
					attribute.String("merged_commit_sha_after", stored.MergedCommitID),
					attribute.Int64("merger_id_after", stored.MergerID),
					attribute.String("pr_status_after", PullRequestStatusName(stored.Status)),
					attribute.Bool("issue_closed_after", readBool(ctx, "issue", "is_closed", stored.IssueID)),
					attribute.Int64("scheduled_auto_merges_after", countRows(ctx, "pull_auto_merge", "pull_id=?", pr.ID)),
				)
			}
		}
		if err != nil && outcome == "failed" {
			failSpan(span, err)
		}
		span.End()
	}()
	if pr.HasMerged {
		outcome = "refused_already_merged"
		return false, fmt.Errorf("PullRequest[%d] already merged", pr.Index)
	}

	pr.HasMerged = true
	pr.MergedCommitID = mergedCommitID
	pr.MergedUnix = mergedTimeStamp
	pr.Merger = merger
	pr.MergerID = merger.ID
	pr.Status = mergeStatus
	// reset the conflicted files as there cannot be any if we're merged
	pr.ConflictedFiles = []string{}

	if pr.MergedCommitID == "" || pr.MergedUnix == 0 || pr.Merger == nil {
		return false, fmt.Errorf("unable to merge PullRequest[%d], some required fields are empty", pr.Index)
	}
	span.SetAttributes(attribute.Bool("issue_closed_before", readBool(ctx, "issue", "is_closed", pr.IssueID)))

	wasAutoMerged := false
	ok, err := db.WithTx2(ctx, func(ctx context.Context) (bool, error) {
		pr.Issue = nil
		if err := pr.LoadIssue(ctx); err != nil {
			return false, err
		}

		if err := pr.Issue.LoadRepo(ctx); err != nil {
			return false, err
		}

		if err := pr.Issue.Repo.LoadOwner(ctx); err != nil {
			return false, err
		}

		// Handle the scheduled auto merge
		_, scheduledAutoMerge, err := pull_model.GetScheduledMergeByPullID(ctx, pr.ID)
		if err != nil {
			return false, err
		}
		span.SetAttributes(attribute.Bool("scheduled_auto_merge_found", scheduledAutoMerge != nil))
		if scheduledAutoMerge != nil {
			wasAutoMerged = scheduledAutoMerge.MergedCommitID == pr.MergedCommitID
			if _, err := pull_model.DeleteScheduledAutoMerge(ctx, pr.ID); err != nil {
				return false, fmt.Errorf("DeleteScheduledAutoMerge[%d]: %v", pr.ID, err)
			}
		}

		// Set issue as closed
		if _, err := issues_model.SetIssueAsClosed(ctx, pr.Issue, pr.Merger, true); err != nil {
			return false, fmt.Errorf("ChangeIssueStatus: %w", err)
		}

		// We need to save all of the data used to compute this merge as it may have already been changed by checkPullRequestBranchMergeable. FIXME: need to set some state to prevent checkPullRequestBranchMergeable from running whilst we are merging.
		if cnt, err := db.GetEngine(ctx).Where("id = ?", pr.ID).
			And("has_merged = ?", false).
			Cols("has_merged, status, merge_base, merged_commit_id, merger_id, merged_unix, conflicted_files").
			Update(pr); err != nil {
			return false, fmt.Errorf("failed to update pr[%d]: %w", pr.ID, err)
		} else if cnt != 1 {
			return false, issues_model.ErrIssueAlreadyChanged
		}

		return true, nil
	})
	if err != nil {
		if errors.Is(err, issues_model.ErrIssueAlreadyChanged) {
			outcome = "refused_changed_concurrently"
		}
		return false, err
	} else if !ok {
		return false, err
	}
	outcome = "done"
	span.SetAttributes(attribute.Bool("was_auto_merged", wasAutoMerged))

	if errPost := markAsMergedPostProcess(ctx, pr.ID, merger, wasAutoMerged); errPost != nil {
		// the merge has succeeded, so any other errors are not critical (the merge can't be undone), just log them
		log.Error("markAsMergedPostProcess: %v", errPost)
		failSpan(span, errPost)
	}
	return true, nil
}

func ShouldDeleteBranchAfterMerge(ctx context.Context, userOption *bool, repo *repo_model.Repository, pr *issues_model.PullRequest) (bool, error) {
	if pr.Flow != issues_model.PullRequestFlowGithub {
		// only support GitHub workflow (branch-based)
		// for agit workflow, there is no branch, so nothing to delete
		// TODO: maybe in the future, it should delete the "agit reference (refs/for/xxxx)"?
		return false, nil
	}

	// if user has set an option, respect it
	if userOption != nil {
		return *userOption, nil
	}

	// otherwise, use repository default
	prUnit, err := repo.GetUnit(ctx, unit.TypePullRequests)
	if err != nil {
		return false, err
	}
	return prUnit.PullRequestsConfig().DefaultDeleteBranchAfterMerge, nil
}
