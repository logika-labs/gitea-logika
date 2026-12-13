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
	"gitea.dev/modules/logika"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

func GetFeedsForDashboard(ctx context.Context, opts activities_model.GetFeedsOptions) (activities_model.ActionList, int64, error) {
	opts.DontCount = opts.RequestedTeam == nil && opts.Date == ""
	results, cnt, err := activities_model.GetFeeds(ctx, opts)
	return results, util.Iif(opts.DontCount, -1, cnt), err
}

// GetFeeds returns actions according to the provided options
func GetFeeds(ctx context.Context, opts activities_model.GetFeedsOptions) (activities_model.ActionList, int64, error) {
	return activities_model.GetFeeds(ctx, opts)
}

// feedCounts is what notifyWatchers wrote for one action: the organization's feed row, the watchers' rows, the watchers
// skipped, and the watchers given a row although they can read none of the repository's units.
type feedCounts struct {
	organization, watchers, skipped, unreadable int
}

// notifyWatchers creates batch of actions for every watcher.
// It could insert duplicate actions for a repository action, like this:
// * Original action: UserID=1 (the real actor), ActUserID=1
// * Organization action: UserID=100 (the repo's org), ActUserID=1
// * Watcher action: UserID=20 (a user who is watching a repo), ActUserID=1
func notifyWatchers(ctx context.Context, act *activities_model.Action, watchers []*repo_model.Watch, permCode, permIssue, permPR []bool) (feeds feedCounts, err error) {
	// MySQL has TEXT length limit 65535.
	// Sometimes the content is "field1|field2|field3", sometimes the content is JSON (ActionMirrorSyncPush, ActionCommitRepo, ActionPushTag, etc...)
	if left, right := util.EllipsisDisplayStringX(act.Content, 65535); right != "" {
		if strings.HasPrefix(act.Content, `{"`) && strings.HasSuffix(act.Content, `}`) {
			// FIXME: at the moment we can do nothing if the content is JSON and it is too long
			act.Content = "{}"
		} else {
			act.Content = left
		}
	}

	// Add feed for actor.
	act.UserID = act.ActUserID
	if err = db.Insert(ctx, act); err != nil {
		return feeds, fmt.Errorf("insert new actioner: %w", err)
	}

	// Add feed for organization
	if act.Repo.Owner.IsOrganization() && act.ActUserID != act.Repo.Owner.ID {
		act.ID = 0
		act.UserID = act.Repo.Owner.ID
		if err = db.Insert(ctx, act); err != nil {
			return feeds, fmt.Errorf("insert new actioner: %w", err)
		}
		feeds.organization++
	}

	for i, watcher := range watchers {
		if act.ActUserID == watcher.UserID {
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
			feeds.skipped++
			continue
		}

		if err = db.Insert(ctx, act); err != nil {
			return feeds, fmt.Errorf("insert new action: %w", err)
		}
		feeds.watchers++
		if !permCode[i] && !permIssue[i] && !permPR[i] {
			feeds.unreadable++
		}
	}

	return feeds, nil
}

// NotifyWatchers creates batch of actions for every watcher.
func NotifyWatchers(ctx context.Context, acts ...*activities_model.Action) (err error) {
	ctx, span := logika.Tracer.Start(ctx, "feed_notify", trace.WithAttributes(attribute.Int64("feed_actions", int64(len(acts)))))
	outcome := "error"
	defer func() {
		span.SetAttributes(attribute.String("outcome", outcome))
		if outcome == "error" {
			logika.Fail(span, err)
		}
		span.End()
	}()
	return db.WithTx(ctx, func(ctx context.Context) error {
		if len(acts) == 0 {
			outcome = "skipped_no_actions"
			return nil
		}

		repoID := acts[0].RepoID
		if repoID == 0 {
			setting.PanicInDevOrTesting("action should belong to a repo")
			return nil
		}
		if err := acts[0].LoadRepo(ctx); err != nil {
			return err
		}
		repo := acts[0].Repo
		if err := repo.LoadOwner(ctx); err != nil {
			return err
		}

		actUserID := acts[0].ActUserID
		span.SetAttributes(
			attribute.Int64("repo_id", repoID),
			attribute.Int64("feed_action_actor_id", actUserID),
			attribute.Int64("feed_op_type", int64(acts[0].OpType)),
			attribute.Bool("repo_is_private", repo.IsPrivate),
		)

		// Add feeds for user self and all watchers.
		watchers, err := repo_model.GetWatchers(ctx, repoID)
		if err != nil {
			return fmt.Errorf("get watchers: %w", err)
		}
		permCode := make([]bool, len(watchers))
		permIssue := make([]bool, len(watchers))
		permPR := make([]bool, len(watchers))
		permLookupFailed := 0
		for i, watcher := range watchers {
			user, err := user_model.GetUserByID(ctx, watcher.UserID)
			if err != nil {
				logika.Fail(span, fmt.Errorf("feed watcher %d: %w", watcher.UserID, err))
				permLookupFailed++
				permCode[i] = false
				permIssue[i] = false
				permPR[i] = false
				continue
			}
			perm, err := access_model.GetIndividualUserRepoPermission(ctx, repo, user)
			if err != nil {
				logika.Fail(span, fmt.Errorf("feed watcher %d permission: %w", watcher.UserID, err))
				permLookupFailed++
				permCode[i] = false
				permIssue[i] = false
				permPR[i] = false
				continue
			}
			permCode[i] = perm.CanRead(unit.TypeCode)
			permIssue[i] = perm.CanRead(unit.TypeIssues)
			permPR[i] = perm.CanRead(unit.TypePullRequests)
		}

		span.SetAttributes(
			attribute.Int64("feed_watchers", int64(len(watchers))),
			attribute.Int64("feed_watcher_lookups_failed", int64(permLookupFailed)),
		)
		var total feedCounts
		defer func() {
			span.SetAttributes(
				attribute.Int64("feed_rows_organization", int64(total.organization)),
				attribute.Int64("feed_rows_watchers", int64(total.watchers)),
				attribute.Int64("feed_watchers_skipped", int64(total.skipped)),
				attribute.Int64("feed_rows_unreadable", int64(total.unreadable)),
			)
		}()

		for _, act := range acts {
			if act.RepoID != repoID {
				setting.PanicInDevOrTesting("action should belong to the same repo, expected[%d], got[%d] ", repoID, act.RepoID)
			}
			if act.ActUserID != actUserID {
				setting.PanicInDevOrTesting("action should have the same actor, expected[%d], got[%d] ", actUserID, act.ActUserID)
			}

			act.Repo = repo
			feeds, err := notifyWatchers(ctx, act, watchers, permCode, permIssue, permPR)
			total.organization += feeds.organization
			total.watchers += feeds.watchers
			total.skipped += feeds.skipped
			total.unreadable += feeds.unreadable
			if err != nil {
				return err
			}
		}
		outcome = "notified"
		return nil
	})
}
