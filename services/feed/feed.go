// Copyright 2024 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package feed

import (
	"context"
	"fmt"
	"strings"

	activities_model "gitea.dev/models/activities"
	"gitea.dev/models/db"
	access_model "gitea.dev/models/perm/access"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unit"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/services/feed")

// feedStats counts the feed rows written for one batch of actions and why watchers got none
type feedStats struct {
	rowsActor, rowsOrg, rowsWatchers, watchersDenied, watchersSelf, rowsToWatchersWithoutRead, contentTruncated int
}

func GetFeedsForDashboard(ctx context.Context, opts activities_model.GetFeedsOptions) (activities_model.ActionList, int64, error) {
	opts.DontCount = opts.RequestedTeam == nil && opts.Date == ""
	results, cnt, err := activities_model.GetFeeds(ctx, opts)
	return results, util.Iif(opts.DontCount, -1, cnt), err
}

// GetFeeds returns actions according to the provided options
func GetFeeds(ctx context.Context, opts activities_model.GetFeedsOptions) (activities_model.ActionList, int64, error) {
	return activities_model.GetFeeds(ctx, opts)
}

// notifyWatchers creates batch of actions for every watcher.
// It could insert duplicate actions for a repository action, like this:
// * Original action: UserID=1 (the real actor), ActUserID=1
// * Organization action: UserID=100 (the repo's org), ActUserID=1
// * Watcher action: UserID=20 (a user who is watching a repo), ActUserID=1
func notifyWatchers(ctx context.Context, act *activities_model.Action, watchers []*repo_model.Watch, permCode, permIssue, permPR []bool, stats *feedStats) error {
	// MySQL has TEXT length limit 65535.
	// Sometimes the content is "field1|field2|field3", sometimes the content is JSON (ActionMirrorSyncPush, ActionCommitRepo, ActionPushTag, etc...)
	if left, right := util.EllipsisDisplayStringX(act.Content, 65535); right != "" {
		stats.contentTruncated++
		if strings.HasPrefix(act.Content, `{"`) && strings.HasSuffix(act.Content, `}`) {
			// FIXME: at the moment we can do nothing if the content is JSON and it is too long
			act.Content = "{}"
		} else {
			act.Content = left
		}
	}

	// Add feed for actor.
	act.UserID = act.ActUserID
	if err := db.Insert(ctx, act); err != nil {
		return fmt.Errorf("insert new actioner: %w", err)
	}
	stats.rowsActor++

	// Add feed for organization
	if act.Repo.Owner.IsOrganization() && act.ActUserID != act.Repo.Owner.ID {
		act.ID = 0
		act.UserID = act.Repo.Owner.ID
		if err := db.Insert(ctx, act); err != nil {
			return fmt.Errorf("insert new actioner: %w", err)
		}
		stats.rowsOrg++
	}

	for i, watcher := range watchers {
		if act.ActUserID == watcher.UserID {
			stats.watchersSelf++
			continue
		}
		act.ID = 0
		act.UserID = watcher.UserID
		act.Repo.Units = nil

		var allowed bool
		switch act.OpType {
		case activities_model.ActionCommitRepo, activities_model.ActionPushTag, activities_model.ActionDeleteTag, activities_model.ActionDeleteBranch:
			allowed = permCode[i] && watcher.IsWatchingAll()
		case activities_model.ActionPublishRelease:
			allowed = permCode[i] && watcher.IncludeReleases
		case activities_model.ActionCreateIssue, activities_model.ActionCommentIssue, activities_model.ActionCloseIssue, activities_model.ActionReopenIssue:
			allowed = permIssue[i] && watcher.IncludeIssues
		case activities_model.ActionCreatePullRequest, activities_model.ActionCommentPull, activities_model.ActionMergePullRequest, activities_model.ActionClosePullRequest,
			activities_model.ActionReopenPullRequest, activities_model.ActionAutoMergePullRequest, activities_model.ActionApprovePullRequest,
			activities_model.ActionRejectPullRequest, activities_model.ActionPullReviewDismissed, activities_model.ActionPullRequestReadyForReview:
			allowed = permPR[i] && watcher.IncludePullRequests
		default:
			allowed = watcher.IsWatchingAll() // repository events have no watch option of their own
		}
		if !allowed {
			stats.watchersDenied++
			continue
		}

		if err := db.Insert(ctx, act); err != nil {
			return fmt.Errorf("insert new action: %w", err)
		}
		stats.rowsWatchers++
		if !permCode[i] && !permIssue[i] && !permPR[i] {
			stats.rowsToWatchersWithoutRead++
		}
	}

	return nil
}

// NotifyWatchers creates batch of actions for every watcher.
func NotifyWatchers(ctx context.Context, acts ...*activities_model.Action) (err error) {
	ctx, span := tracer.Start(ctx, "feed_watchers_notify", trace.WithAttributes(attribute.Int("feed_actions", len(acts))))
	var stats feedStats
	outcome := "done"
	defer func() {
		span.SetAttributes(
			attribute.Int("feed_rows_actor", stats.rowsActor),
			attribute.Int("feed_rows_org", stats.rowsOrg),
			attribute.Int("feed_rows_watchers", stats.rowsWatchers),
			attribute.Int("feed_watcher_skips_self", stats.watchersSelf),
			attribute.Int("feed_watcher_skips_denied", stats.watchersDenied),
			attribute.Int("feed_rows_to_watchers_without_read", stats.rowsToWatchersWithoutRead),
			attribute.Int("feed_content_truncated", stats.contentTruncated),
		)
		if err != nil {
			outcome = "failed"
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.SetAttributes(attribute.String("outcome", outcome))
		span.End()
	}()

	return db.WithTx(ctx, func(ctx context.Context) error {
		if len(acts) == 0 {
			outcome = "skipped_empty"
			return nil
		}
		span.SetAttributes(
			attribute.Int64("repo_id", acts[0].RepoID),
			attribute.Int64("actor_id", acts[0].ActUserID),
			attribute.Int("feed_op_type", int(acts[0].OpType)),
			attribute.String("feed_ref_kind", refKind(acts[0].RefName)),
		)

		repoID := acts[0].RepoID
		if repoID == 0 {
			setting.PanicInDevOrTesting("action should belong to a repo")
			outcome = "skipped_no_repo"
			return nil
		}
		if err := acts[0].LoadRepo(ctx); err != nil {
			return err
		}
		repo := acts[0].Repo
		if err := repo.LoadOwner(ctx); err != nil {
			return err
		}
		span.SetAttributes(
			attribute.Int64("repo_owner_id", repo.Owner.ID),
			attribute.Bool("repo_owner_is_org", repo.Owner.IsOrganization()),
			attribute.Bool("repo_is_private", repo.IsPrivate),
		)

		actUserID := acts[0].ActUserID

		// Add feeds for user self and all watchers.
		watchers, err := repo_model.GetWatchers(ctx, repoID)
		if err != nil {
			return fmt.Errorf("get watchers: %w", err)
		}
		permCode := make([]bool, len(watchers))
		permIssue := make([]bool, len(watchers))
		permPR := make([]bool, len(watchers))
		unreadable := 0
		defer func() {
			span.SetAttributes(attribute.Int("watchers_found", len(watchers)), attribute.Int("watchers_permission_unknown", unreadable))
		}()
		for i, watcher := range watchers {
			user, err := user_model.GetUserByID(ctx, watcher.UserID)
			if err != nil {
				unreadable++
				permCode[i] = false
				permIssue[i] = false
				permPR[i] = false
				continue
			}
			perm, err := access_model.GetIndividualUserRepoPermission(ctx, repo, user)
			if err != nil {
				unreadable++
				permCode[i] = false
				permIssue[i] = false
				permPR[i] = false
				continue
			}
			permCode[i] = perm.CanRead(unit.TypeCode)
			permIssue[i] = perm.CanRead(unit.TypeIssues)
			permPR[i] = perm.CanRead(unit.TypePullRequests)
		}

		for _, act := range acts {
			if act.RepoID != repoID {
				setting.PanicInDevOrTesting("action should belong to the same repo, expected[%d], got[%d] ", repoID, act.RepoID)
			}
			if act.ActUserID != actUserID {
				setting.PanicInDevOrTesting("action should have the same actor, expected[%d], got[%d] ", actUserID, act.ActUserID)
			}

			act.Repo = repo
			if err := notifyWatchers(ctx, act, watchers, permCode, permIssue, permPR, &stats); err != nil {
				return err
			}
		}
		return nil
	})
}

func refKind(refName string) string {
	switch {
	case refName == "":
		return "none"
	case strings.HasPrefix(refName, "refs/tags/"):
		return "tag"
	case strings.HasPrefix(refName, "refs/heads/"):
		return "branch"
	}
	return "other"
}
