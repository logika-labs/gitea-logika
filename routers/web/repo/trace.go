// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"errors"

	"gitea.dev/models/db"
	git_model "gitea.dev/models/git"
	issues_model "gitea.dev/models/issues"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unit"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/git"
	"gitea.dev/modules/optional"
	"gitea.dev/modules/util"
	"gitea.dev/routers/common"
	"gitea.dev/routers/web/repo/repotrace"
	asymkey_service "gitea.dev/services/asymkey"
	"gitea.dev/services/context"
	issue_service "gitea.dev/services/issue"
	pull_service "gitea.dev/services/pull"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

func issueUnit(isPull bool) unit.Type {
	return util.Iif(isPull, unit.TypePullRequests, unit.TypeIssues)
}

// setIssueSpanAttrs logs the issue a handler acts on, and the actor's rights on its unit, on the handler's span
func setIssueSpanAttrs(ctx *context.Context, issue *issues_model.Issue) {
	trace.SpanFromContext(ctx).SetAttributes(
		attribute.Int64("issue_id", issue.ID),
		attribute.Int64("issue_repo_id", issue.RepoID),
		attribute.Bool("issue_is_pull", issue.IsPull),
		attribute.Int64("issue_poster_id", issue.PosterID),
		attribute.Bool("issue_is_locked", issue.IsLocked),
		attribute.Bool("issue_is_closed", issue.IsClosed),
		attribute.Int64("unit_access_mode", repotrace.UnitMode(ctx, issueUnit(issue.IsPull))),
	)
}

// setIssuesSpanAttrs logs a batch of issues by count, the ones outside the repository, and the actor's weakest right over their units
func setIssuesSpanAttrs(ctx *context.Context, issues issues_model.IssueList) {
	foreign := 0
	weakest := int64(-1)
	for _, issue := range issues {
		if issue.RepoID != ctx.Repo.Repository.ID {
			foreign++
		}
		if mode := repotrace.UnitMode(ctx, issueUnit(issue.IsPull)); weakest < 0 || mode < weakest {
			weakest = mode
		}
	}
	attrs := []attribute.KeyValue{
		attribute.Int64("issue_count", int64(len(issues))),
		attribute.Int64("issues_foreign_count", int64(foreign)),
	}
	if weakest >= 0 {
		attrs = append(attrs, attribute.Int64("unit_access_mode", weakest))
	}
	trace.SpanFromContext(ctx).SetAttributes(attrs...)
}

// startIssueUpdate opens the issue_update span of a handler changing issues or pulls
func startIssueUpdate(ctx *context.Context, action string) *repotrace.Handler {
	return repotrace.StartRepoHandler(ctx, "issue_update",
		attribute.String("issue_action", action),
		attribute.Bool("repo_is_archived", ctx.Repo.Repository.IsArchived),
		attribute.Int64("repo_access_mode", repotrace.RepoMode(ctx)),
	)
}

// startCommentWrite opens the issue_comment_write span of a handler writing an issue or pull comment
func startCommentWrite(ctx *context.Context, action string) *repotrace.Handler {
	return repotrace.StartRepoHandler(ctx, "issue_comment_write",
		attribute.String("comment_action", action),
		attribute.Bool("repo_is_archived", ctx.Repo.Repository.IsArchived),
	)
}

// setTimetrackerSpanAttrs logs what decides whether the actor may track time on the issue
func setTimetrackerSpanAttrs(ctx *context.Context, issue *issues_model.Issue) {
	isAssigned, _ := issues_model.IsUserAssignedToIssue(ctx, issue, repotrace.DoerID(ctx))
	trace.SpanFromContext(ctx).SetAttributes(
		attribute.Bool("timetracker_enabled", ctx.Repo.Repository.IsTimetrackerEnabled(ctx)),
		attribute.Bool("timetracking_contributors_only", ctx.Repo.Repository.AllowOnlyContributorsToTrackTime(ctx)),
		attribute.Bool("actor_is_assignee", isAssigned),
	)
}

// startTrackerWrite opens the repo_tracker_write span of a handler writing labels, milestones or projects
func startTrackerWrite(ctx *context.Context, action string, attrs ...attribute.KeyValue) *repotrace.Handler {
	return repotrace.StartRepoHandler(ctx, "repo_tracker_write", append([]attribute.KeyValue{
		attribute.String("tracker_action", action),
		attribute.Bool("repo_is_archived", ctx.Repo.Repository.IsArchived),
		attribute.Int64("unit_access_mode", repotrace.UnitMode(ctx, unit.TypeIssues, unit.TypePullRequests)),
		attribute.Int64("repo_access_mode", repotrace.RepoMode(ctx)),
	}, attrs...)...)
}

// startPullMerge opens the pull_merge span of a handler merging a pull request or cancelling its auto-merge
func startPullMerge(ctx *context.Context, action string) *repotrace.Handler {
	return repotrace.StartRepoHandler(ctx, "pull_merge",
		attribute.String("merge_action", action),
		attribute.Bool("repo_is_archived", ctx.Repo.Repository.IsArchived),
		attribute.Int64("code_access_mode", repotrace.UnitMode(ctx, unit.TypeCode)),
		attribute.Int64("repo_access_mode", repotrace.RepoMode(ctx)),
	)
}

// startPullUpdate opens the pull_update span of a handler changing a pull request's branches or settings
func startPullUpdate(ctx *context.Context, action string) *repotrace.Handler {
	return repotrace.StartRepoHandler(ctx, "pull_update",
		attribute.String("pull_action", action),
		attribute.Bool("repo_is_archived", ctx.Repo.Repository.IsArchived),
		attribute.Int64("code_access_mode", repotrace.UnitMode(ctx, unit.TypeCode)),
	)
}

// mergeRefusalReason names the merge refusal an error stands for; anything else is failed by the caller
func mergeRefusalReason(err error) string {
	var pushRejected *git.ErrPushRejected
	switch {
	case errors.Is(err, pull_service.ErrIsClosed):
		return "closed"
	case errors.Is(err, pull_service.ErrNoPermissionToMerge):
		return "no_permission"
	case errors.Is(err, pull_service.ErrHasMerged):
		return "has_merged"
	case errors.Is(err, pull_service.ErrIsWorkInProgress):
		return "work_in_progress"
	case errors.Is(err, pull_service.ErrNotMergeableState), errors.Is(err, pull_service.ErrNotReadyToMerge):
		return "not_ready"
	case asymkey_service.IsErrWontSign(err):
		return "wont_sign"
	case errors.Is(err, pull_service.ErrHeadCommitsNotAllVerified):
		return "unverified_commits"
	case errors.Is(err, pull_service.ErrDependenciesLeft):
		return "dependencies_left"
	case pull_service.IsErrInvalidMergeStyle(err):
		return "invalid_merge_style"
	case errors.As(err, &pull_service.ErrMergeConflicts{}):
		return "merge_conflict"
	case errors.As(err, &pull_service.ErrRebaseConflicts{}):
		return "rebase_conflict"
	case pull_service.IsErrMergeUnrelatedHistories(err):
		return "unrelated_histories"
	case git.IsErrPushOutOfDate(err):
		return "push_out_of_date"
	case pull_service.IsErrSHADoesNotMatch(err):
		return "head_out_of_date"
	case errors.As(err, &pushRejected):
		return "push_rejected"
	}
	return "unknown"
}

// startReviewWrite opens the pull_review_write span of a handler writing pull request reviews
func startReviewWrite(ctx *context.Context, action string) *repotrace.Handler {
	return repotrace.StartRepoHandler(ctx, "pull_review_write",
		attribute.String("review_action", action),
		attribute.Bool("repo_is_archived", ctx.Repo.Repository.IsArchived),
		attribute.Int64("repo_access_mode", repotrace.RepoMode(ctx)),
	)
}

// errorUnwrapsForUser tells an error Gitea answers as the user's own mistake (a 4xx with its message) from a failure
func errorUnwrapsForUser(err error) bool {
	if errors.Is(err, util.ErrNotExist) {
		return true
	}
	msg, _ := util.ErrorUnwrapForUser(err)
	return msg != ""
}

// logBranchExistsAfter logs whether the branch exists in the repository after the write, as the branch table holds it
func logBranchExistsAfter(ctx *context.Context, branchName string) {
	span := repotrace.CurrentRepoHandler(ctx)
	exists, err := git_model.IsBranchExist(ctx, ctx.Repo.Repository.ID, branchName)
	span.Fail(err)
	span.Span.SetAttributes(attribute.Bool("branch_exists_after", exists))
}

// logReleaseStored logs the release or tag row of the tag name as stored after the write
func logReleaseStored(ctx *context.Context, tagName string) {
	span := repotrace.CurrentRepoHandler(ctx)
	stored, err := repo_model.GetRelease(ctx, ctx.Repo.Repository.ID, tagName)
	if err != nil {
		span.Fail(err)
		return
	}
	span.Span.SetAttributes(
		attribute.Int64("release_id", stored.ID),
		attribute.Int64("release_repo_id_after", stored.RepoID),
		attribute.String("release_tag_name_after", stored.TagName),
		attribute.Bool("release_is_tag_after", stored.IsTag),
		attribute.Bool("release_is_draft_after", stored.IsDraft),
		attribute.Bool("release_is_prerelease_after", stored.IsPrerelease),
	)
}

// repoCreateRefusal names why creating, forking or migrating a repository was refused for the client, empty when the error is no refusal
func repoCreateRefusal(err error) string {
	var errNameReserved db.ErrNameReserved
	var errNamePatternNotAllowed db.ErrNamePatternNotAllowed
	switch {
	case repo_model.IsErrReachLimitOfRepo(err):
		return "repo_limit_reached"
	case repo_model.IsErrRepoAlreadyExist(err):
		return "repo_exists"
	case repo_model.IsErrRepoFilesAlreadyExist(err):
		return "repo_files_exist"
	case errors.As(err, &errNameReserved):
		return "name_reserved"
	case errors.As(err, &errNamePatternNotAllowed):
		return "name_pattern_not_allowed"
	case errors.Is(err, user_model.ErrBlockedUser):
		return "blocked_user"
	}
	return ""
}

// logRepoAfter reads back the repository a handler created, forked or transferred
func logRepoAfter(ctx *context.Context, repoID int64) {
	span := trace.SpanFromContext(ctx)
	repo, err := repo_model.GetRepositoryByID(ctx, repoID)
	if repo_model.IsErrRepoNotExist(err) {
		span.SetAttributes(attribute.Bool("repo_exists_after", false))
	}
	if err != nil {
		return
	}
	span.SetAttributes(
		attribute.Bool("repo_exists_after", true),
		attribute.Int64("repo_owner_id_after", repo.OwnerID),
		attribute.Bool("repo_private_after", repo.IsPrivate),
		attribute.Bool("repo_is_fork_after", repo.IsFork),
		attribute.Int64("fork_id_after", repo.ForkID),
		attribute.Int64("repo_status_after", int64(repo.Status)),
	)
}

// logPullMergedAfter reads back whether the pull request is stored as merged
func logPullMergedAfter(ctx *context.Context, prID int64) {
	if pr, err := issues_model.GetPullRequestByID(ctx, prID); err == nil {
		trace.SpanFromContext(ctx).SetAttributes(attribute.Bool("pr_has_merged_after", pr.HasMerged))
	}
}

// logIssuesStatusAfter counts the issues read back in another state than the one asked, merged pulls aside
func logIssuesStatusAfter(ctx *context.Context, issues issues_model.IssueList, closed bool) {
	ids := make([]int64, 0, len(issues))
	for _, issue := range issues {
		ids = append(ids, issue.ID)
	}
	after, err := issues_model.GetIssuesByIDs(ctx, ids)
	if err != nil {
		return
	}
	if err := after.LoadPullRequests(ctx); err != nil {
		return
	}
	var mismatched int64
	for _, issue := range after {
		if issue.IsClosed != closed && (!issue.IsPull || !issue.PullRequest.HasMerged) {
			mismatched++
		}
	}
	trace.SpanFromContext(ctx).SetAttributes(attribute.Int64("issues_status_mismatched_after", mismatched))
}

// issueTypeFilter chooses the issue list's type filter from the one asked and the actor's issues and pulls access, logging both beside the choice
func issueTypeFilter(ctx *context.Context, typ string) (optional.Option[bool], bool) {
	isPull, ok := common.ParseIssueFilterTypeIsPullWithPermission(ctx.Repo.Permission, typ)
	trace.SpanFromContext(ctx).SetAttributes(
		attribute.String("issue_type_filter", typ),
		attribute.Int64("issues_access_mode", int64(ctx.Repo.Permission.UnitAccessMode(unit.TypeIssues))),
		attribute.Int64("pulls_access_mode", int64(ctx.Repo.Permission.UnitAccessMode(unit.TypePullRequests))),
		attribute.String("issue_type_chosen", util.Iif(!ok, "", util.Iif(!isPull.Has(), "all", util.Iif(isPull.Value(), "pulls", "issues")))),
	)
	return isPull, ok
}

// issueLockedForDoer decides whether the lock keeps the actor from commenting, logging its inputs beside the verdict
func issueLockedForDoer(ctx *context.Context, issue *issues_model.Issue) bool {
	locked := issue_service.IsLockedForDoer(issue, ctx.Repo.Permission)
	trace.SpanFromContext(ctx).SetAttributes(
		attribute.Bool("issue_is_locked", issue.IsLocked),
		attribute.Bool("actor_can_write_unit", ctx.Repo.Permission.CanWriteIssuesOrPulls(issue.IsPull)),
		attribute.Bool("issue_locked_for_actor", locked),
	)
	return locked
}
