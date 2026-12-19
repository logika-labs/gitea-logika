// Copyright 2021 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package issue

import (
	"context"
	"errors"
	"fmt"
	"html"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	issues_model "gitea.dev/models/issues"
	access_model "gitea.dev/models/perm/access"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unit"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/container"
	"gitea.dev/modules/git"
	"gitea.dev/modules/log"
	"gitea.dev/modules/references"
	"gitea.dev/modules/repository"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

const (
	secondsByMinute = float64(time.Minute / time.Second) // seconds in a minute
	secondsByHour   = 60 * secondsByMinute               // seconds in an hour
	secondsByDay    = 8 * secondsByHour                  // seconds in a day
	secondsByWeek   = 5 * secondsByDay                   // seconds in a week
	secondsByMonth  = 4 * secondsByWeek                  // seconds in a month
)

var reDuration = regexp.MustCompile(`(?i)^(?:(\d+([\.,]\d+)?)(?:mo))?(?:(\d+([\.,]\d+)?)(?:w))?(?:(\d+([\.,]\d+)?)(?:d))?(?:(\d+([\.,]\d+)?)(?:h))?(?:(\d+([\.,]\d+)?)(?:m))?$`)

// timeLogToAmount parses time log string and returns amount in seconds
func timeLogToAmount(str string) int64 {
	matches := reDuration.FindAllStringSubmatch(str, -1)
	if len(matches) == 0 {
		return 0
	}

	match := matches[0]

	var a int64

	// months
	if len(match[1]) > 0 {
		mo, _ := strconv.ParseFloat(strings.Replace(match[1], ",", ".", 1), 64)
		a += int64(mo * secondsByMonth)
	}

	// weeks
	if len(match[3]) > 0 {
		w, _ := strconv.ParseFloat(strings.Replace(match[3], ",", ".", 1), 64)
		a += int64(w * secondsByWeek)
	}

	// days
	if len(match[5]) > 0 {
		d, _ := strconv.ParseFloat(strings.Replace(match[5], ",", ".", 1), 64)
		a += int64(d * secondsByDay)
	}

	// hours
	if len(match[7]) > 0 {
		h, _ := strconv.ParseFloat(strings.Replace(match[7], ",", ".", 1), 64)
		a += int64(h * secondsByHour)
	}

	// minutes
	if len(match[9]) > 0 {
		d, _ := strconv.ParseFloat(strings.Replace(match[9], ",", ".", 1), 64)
		a += int64(d * secondsByMinute)
	}

	return a
}

func issueAddTime(ctx context.Context, issue *issues_model.Issue, doer *user_model.User, time time.Time, timeLog string) error {
	amount := timeLogToAmount(timeLog)
	if amount == 0 {
		return nil
	}

	_, err := issues_model.AddTime(ctx, doer, issue, amount, time)
	return err
}

// isSelfReference checks if a commit is the merge commit of the PR it references.
// This prevents creating self-referencing timeline entries when a PR merge commit
// contains a reference to its own PR number in the commit message.
func isSelfReference(ctx context.Context, issue *issues_model.Issue, commitSHA string) bool {
	if !issue.IsPull {
		return false
	}

	if err := issue.LoadPullRequest(ctx); err != nil {
		if !issues_model.IsErrPullRequestNotExist(err) {
			log.Error("LoadPullRequest: %v", err)
		}
		return false
	}

	return issue.PullRequest.MergedCommitID == commitSHA
}

// getIssueFromRef returns the issue referenced by a ref. Returns a nil *Issue
// if the provided ref references a non-existent issue.
func getIssueFromRef(ctx context.Context, repo *repo_model.Repository, index int64) (*issues_model.Issue, error) {
	issue, err := issues_model.GetIssueByIndex(ctx, repo.ID, index)
	if err != nil {
		if issues_model.IsErrIssueNotExist(err) {
			return nil, nil //nolint:nilnil // return nil to indicate that the object does not exist
		}
		return nil, err
	}
	return issue, nil
}

// UpdateIssuesCommit checks if issues are manipulated by commit message.
func UpdateIssuesCommit(ctx context.Context, doer *user_model.User, repo *repo_model.Repository, commits []*repository.PushCommit, branchName string) (err error) {
	ctx, span := tracer.Start(ctx, "issue_commit_refs_process", trace.WithAttributes(
		attribute.Int64("repo_id", repo.ID),
		attribute.Int64("actor_id", doer.ID),
		attribute.String("branch_name", branchName),
		attribute.Int("push_commits", len(commits)),
	))
	var refsFound, refsUnresolved, refsDuplicate, refsProcessed int
	defer func() {
		outcome := "done"
		if err != nil {
			outcome = "failed"
			failSpan(span, err)
		}
		span.SetAttributes(
			attribute.String("outcome", outcome),
			attribute.Int("xrefs_found", refsFound),
			attribute.Int("xrefs_unresolved", refsUnresolved),
			attribute.Int("xrefs_duplicate", refsDuplicate),
			attribute.Int("xrefs_processed", refsProcessed),
		)
		span.End()
	}()
	// Commits are appended in the reverse order.
	for _, c := range slices.Backward(commits) {
		type markKey struct {
			ID     int64
			Action references.XRefAction
		}

		refMarked := make(container.Set[markKey])
		var refRepo *repo_model.Repository
		var refIssue *issues_model.Issue
		var err error
		for _, ref := range references.FindAllIssueReferences(c.Message) {
			refsFound++
			// issue is from another repo
			if len(ref.Owner) > 0 && len(ref.Name) > 0 {
				refRepo, err = repo_model.GetRepositoryByOwnerAndName(ctx, ref.Owner, ref.Name)
				if err != nil {
					if repo_model.IsErrRepoNotExist(err) {
						log.Warn("Repository referenced in commit but does not exist: %v", err)
					} else {
						log.Error("repo_model.GetRepositoryByOwnerAndName: %v", err)
						failSpan(span, err)
					}
					refsUnresolved++
					continue
				}
			} else {
				refRepo = repo
			}
			if refIssue, err = getIssueFromRef(ctx, refRepo, ref.Index); err != nil {
				return err
			}
			if refIssue == nil {
				refsUnresolved++
				continue
			}

			perm, err := access_model.GetDoerRepoPermission(ctx, refRepo, doer)
			if err != nil {
				return err
			}

			key := markKey{ID: refIssue.ID, Action: ref.Action}
			if !refMarked.Add(key) {
				refsDuplicate++
				continue
			}
			refsProcessed++
			if err := processCommitRef(ctx, doer, repo, refRepo, refIssue, perm, c, ref, branchName); err != nil {
				return err
			}
		}
	}
	return nil
}

// processCommitRef comments on an issue a pushed commit references, and closes or reopens it when the commit says so
// and the pusher may; one xref child span with the inputs of each decision
func processCommitRef(ctx context.Context, doer *user_model.User, repo, refRepo *repo_model.Repository, refIssue *issues_model.Issue, perm access_model.Permission, c *repository.PushCommit, ref references.IssueReference, branchName string) (err error) {
	unitType := util.Iif(refIssue.IsPull, unit.TypePullRequests, unit.TypeIssues)
	ctx, span := tracer.Start(ctx, "issue_commit_refs_process.xref", trace.WithAttributes(
		attribute.Int64("xref_issue_id", refIssue.ID),
		attribute.Int64("xref_repo_id", refRepo.ID),
		attribute.Bool("xref_issue_is_pull", refIssue.IsPull),
		attribute.Bool("xref_names_pull", ref.IsPull),
		attribute.String("xref_action", xrefActionName(ref.Action)),
		attribute.String("commit_sha", c.Sha1),
		attribute.Int("xref_unit_access_mode", int(perm.UnitAccessMode(unitType))),
		attribute.Int("repo_access_mode", int(perm.AccessMode)),
		attribute.Bool("actor_is_xref_poster", refIssue.PosterID == doer.ID),
		attribute.Bool("xref_issue_closed_before", refIssue.IsClosed),
		attribute.String("xref_issue_branch", strings.TrimPrefix(refIssue.Ref, git.BranchPrefix)),
		attribute.String("branch_name", branchName),
		attribute.String("default_branch", repo.DefaultBranch),
		attribute.Bool("close_issues_via_any_branch", repo.CloseIssuesViaCommitInAnyBranch),
	))
	outcome := "failed"
	defer func() {
		if err != nil {
			failSpan(span, err)
		}
		span.SetAttributes(attribute.String("outcome", outcome), attribute.Bool("xref_issue_closed_after", readBool(ctx, "issue", "is_closed", refIssue.ID)))
		span.End()
	}()

	// FIXME: this kind of condition is all over the code, it should be consolidated in a single place
	canclose := perm.IsAdmin() || perm.IsOwner() || perm.CanWriteIssuesOrPulls(refIssue.IsPull) || refIssue.PosterID == doer.ID
	cancomment := canclose || perm.CanReadIssuesOrPulls(refIssue.IsPull)

	// Don't proceed if the user can't comment
	if !cancomment {
		outcome = "skipped_no_access"
		return nil
	}

	// Skip self-references: if this commit is the merge commit of the PR it references
	if refIssue.IsPull {
		if err := refIssue.LoadPullRequest(ctx); err == nil {
			span.SetAttributes(attribute.String("xref_pull_merged_commit_sha", refIssue.PullRequest.MergedCommitID))
		}
	}
	if isSelfReference(ctx, refIssue, c.Sha1) {
		outcome = "skipped_self_reference"
		return nil
	}

	message := fmt.Sprintf(`<a href="%s/commit/%s">%s</a>`, html.EscapeString(repo.Link()), html.EscapeString(url.PathEscape(c.Sha1)), html.EscapeString(strings.SplitN(c.Message, "\n", 2)[0]))
	if err = CreateRefComment(ctx, doer, refRepo, refIssue, message, c.Sha1); err != nil {
		if errors.Is(err, user_model.ErrBlockedUser) {
			outcome = "skipped_blocked"
			return nil
		}
		return err
	}
	outcome = "commented"

	// Only issues can be reopened this way, and user needs the correct permissions
	if !canclose || (refIssue.IsPull && ref.Action == references.XRefActionReopens) {
		return nil
	}

	// Only process closing/reopening keywords
	if ref.Action != references.XRefActionCloses && ref.Action != references.XRefActionReopens {
		return nil
	}

	// With an external tracker, pull requests are referenced as "!N"
	if !ref.IsPull && refIssue.IsPull && refRepo.UnitEnabled(ctx, unit.TypeExternalTracker) {
		outcome = "commented_external_tracker"
		return nil
	}

	if !repo.CloseIssuesViaCommitInAnyBranch {
		// If the issue was specified to be in a particular branch, don't allow commits in other branches to close it
		if refIssue.Ref != "" {
			issueBranchName := strings.TrimPrefix(refIssue.Ref, git.BranchPrefix)
			if branchName != issueBranchName {
				outcome = "commented_other_branch"
				return nil
			}
			// Otherwise, only process commits to the default branch
		} else if branchName != repo.DefaultBranch {
			outcome = "commented_other_branch"
			return nil
		}
	}

	refIssue.Repo = refRepo
	if ref.Action == references.XRefActionCloses && !refIssue.IsClosed {
		if len(ref.TimeLog) > 0 {
			amount := timeLogToAmount(ref.TimeLog)
			span.SetAttributes(attribute.String("time_log_requested", ref.TimeLog), attribute.Int64("time_log_seconds", amount))
			if err := issueAddTime(ctx, refIssue, doer, c.Timestamp, ref.TimeLog); err != nil {
				return err
			}
		}
		if err := CloseIssue(ctx, refIssue, doer, c.Sha1); err != nil {
			return err
		}
		outcome = "closed"
	} else if ref.Action == references.XRefActionReopens && refIssue.IsClosed {
		if err := ReopenIssue(ctx, refIssue, doer, c.Sha1); err != nil {
			return err
		}
		outcome = "reopened"
	}
	return nil
}

func xrefActionName(a references.XRefAction) string {
	switch a {
	case references.XRefActionCloses:
		return "closes"
	case references.XRefActionReopens:
		return "reopens"
	case references.XRefActionNeutered:
		return "neutered"
	}
	return "none"
}
