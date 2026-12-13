// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"strings"
	"unicode/utf8"

	issues_model "gitea.dev/models/issues"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unit"
	"gitea.dev/modules/optional"
	"gitea.dev/modules/setting"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
)

// issueBase is who asked and in which repository, the start of every issue-area handler's span.
func issueBase(ctx *context.APIContext, attrs ...attribute.KeyValue) []attribute.KeyValue {
	var doerID int64
	if ctx.Doer != nil {
		doerID = ctx.Doer.ID
	}
	out := []attribute.KeyValue{attribute.Int64("user_id", doerID)}
	if ctx.Repo != nil && ctx.Repo.Repository != nil {
		out = append(out, attribute.Int64("repo_id", ctx.Repo.Repository.ID))
	}
	return append(out, attrs...)
}

// issueFacts is the issue a handler works on and what the doer holds on it.
func issueFacts(ctx *context.APIContext, issue *issues_model.Issue) []attribute.KeyValue {
	return []attribute.KeyValue{
		attribute.Int64("issue_id", issue.ID),
		attribute.Bool("issue_is_pull", issue.IsPull),
		attribute.Bool("doer_is_repo_writer", ctx.Repo.Permission.CanWriteIssuesOrPulls(issue.IsPull)),
		attribute.Bool("api_doer_is_issue_poster", ctx.Doer != nil && issue.IsPoster(ctx.Doer.ID)),
	}
}

// listFacts is what a list answered: rows returned beside the total its header reports and the page asked for.
// A total or limit of -1 is left off.
func listFacts(returned int, total int64, limit, page int) []attribute.KeyValue {
	out := []attribute.KeyValue{attribute.Int("api_list_returned", returned)}
	if total >= 0 {
		out = append(out, attribute.Int64("api_list_total", total))
	}
	if limit > 0 {
		out = append(out, attribute.Int("api_list_limit", limit))
	}
	if page > 0 {
		out = append(out, attribute.Int("api_list_page", page))
	}
	return out
}

// commentFacts is the comment a handler works on and what the doer holds on it.
func commentFacts(ctx *context.APIContext, comment *issues_model.Comment) []attribute.KeyValue {
	return append(issueFacts(ctx, comment.Issue),
		attribute.Int64("comment_id", comment.ID),
		attribute.Int64("comment_poster_id", comment.PosterID),
		attribute.Bool("api_doer_is_comment_poster", ctx.Doer != nil && comment.OriginalAuthorID == 0 && comment.PosterID == ctx.Doer.ID),
		attribute.Bool("issue_is_locked", comment.Issue.IsLocked),
		attribute.Bool("comment_type_has_content", comment.Type.HasContentSupport()),
		attribute.Int64("api_object_repo_id", comment.Issue.RepoID))
}

// labelFactsOf is how many labels the issue holds now, under key.
func labelFactsOf(ctx *context.APIContext, issue *issues_model.Issue, key string) []attribute.KeyValue {
	labels, err := issues_model.GetLabelsByIssueID(ctx, issue.ID)
	if err != nil {
		return nil
	}
	return []attribute.KeyValue{attribute.Int(key, len(labels))}
}

// labelFactsAfter is what the issue holds after a label change: how many labels, and how many belong to neither the
// repository nor its owning organization.
func labelFactsAfter(ctx *context.APIContext, labels []*issues_model.Label) []attribute.KeyValue {
	foreign := 0
	for _, l := range labels {
		if l.RepoID == ctx.Repo.Repository.ID {
			continue
		}
		if l.OrgID != 0 && ctx.Repo.Owner.IsOrganization() && l.OrgID == ctx.Repo.Owner.ID {
			continue
		}
		foreign++
	}
	return []attribute.KeyValue{attribute.Int("issue_labels_stored", len(labels)), attribute.Int("issue_labels_stored_foreign", foreign)}
}

// unitFacts is whether the doer can read each unit an issue or pull request lives in.
func unitFacts(ctx *context.APIContext) []attribute.KeyValue {
	return []attribute.KeyValue{
		attribute.Bool("api_doer_can_read_issues_unit", ctx.Repo.Permission.CanRead(unit.TypeIssues)),
		attribute.Bool("api_doer_can_read_pulls_unit", ctx.Repo.Permission.CanRead(unit.TypePullRequests)),
	}
}

// reactionRequest is what a reaction change asked for.
func reactionRequest(target, reaction string, create bool) []attribute.KeyValue {
	action := "delete"
	if create {
		action = "create"
	}
	return []attribute.KeyValue{
		attribute.String("api_reaction_target", target),
		attribute.String("api_reaction_action", action),
		attribute.Int("reaction_type_length", len(reaction)),
		attribute.Bool("reaction_type_allowed", setting.UI.ReactionsLookup.Contains(reaction)),
	}
}

// reactionRowsAfter is how many rows the doer's reaction of this type has on the issue or comment now.
func reactionRowsAfter(ctx *context.APIContext, issueID, commentID int64, reaction string) []attribute.KeyValue {
	if ctx.Doer == nil {
		return nil
	}
	opts := issues_model.FindReactionsOptions{IssueID: issueID, CommentID: commentID, Reaction: reaction, UserID: ctx.Doer.ID}
	if commentID == 0 {
		opts.CommentID = -1
	}
	rows, _, err := issues_model.FindReactions(ctx, opts)
	if err != nil {
		return nil
	}
	return []attribute.KeyValue{attribute.Int("reaction_rows_after", len(rows))}
}

// timeTrackerFacts is what time tracking holds for the issue and the doer, before a tracked-time change.
func timeTrackerFacts(ctx *context.APIContext, issue *issues_model.Issue) []attribute.KeyValue {
	return append(issueFacts(ctx, issue),
		attribute.Bool("doer_is_repo_admin", ctx.IsUserRepoAdmin()),
		attribute.Bool("doer_is_site_admin", ctx.Doer != nil && ctx.Doer.IsAdmin),
		attribute.Bool("api_timetracker_enabled", ctx.Repo.Repository.IsTimetrackerEnabled(ctx)),
		attribute.Bool("api_doer_can_use_timetracker", ctx.Repo.CanUseTimetracker(ctx, issue, ctx.Doer)))
}

// trackedTimeScope is whose times a list was asked for, beside what the doer may see.
func trackedTimeScope(ctx *context.APIContext, userFilter string, filterUserID int64) []attribute.KeyValue {
	return []attribute.KeyValue{
		attribute.Bool("api_list_user_filter_set", userFilter != ""),
		attribute.Bool("api_list_user_filter_is_doer", ctx.Doer != nil && filterUserID == ctx.Doer.ID),
		attribute.Bool("doer_is_repo_writer", ctx.IsUserRepoWriter([]unit.Type{unit.TypeIssues})),
		attribute.Bool("doer_is_site_admin", ctx.Doer != nil && ctx.Doer.IsAdmin),
	}
}

// trackedTimeRows counts the rows of a tracked-time list that are outside what the list is for: another user's than the
// one asked for, another repository's, and (apart from the doer's own) any at all.
func trackedTimeRows(ctx *context.APIContext, rows issues_model.TrackedTimeList, userID int64, repoScoped bool) []attribute.KeyValue {
	notDoer, otherUser, otherRepo := 0, 0, 0
	for _, t := range rows {
		if ctx.Doer == nil || t.UserID != ctx.Doer.ID {
			notDoer++
		}
		if userID != 0 && t.UserID != userID {
			otherUser++
		}
		if repoScoped && t.Issue != nil && t.Issue.RepoID != ctx.Repo.Repository.ID {
			otherRepo++
		}
	}
	return []attribute.KeyValue{
		attribute.Int("api_list_rows_not_doer", notDoer),
		attribute.Int("api_list_rows_other_user", otherUser),
		attribute.Int("api_list_rows_other_repo", otherRepo),
	}
}

// attachmentFacts is where an attachment says it belongs.
func attachmentFacts(attachment *repo_model.Attachment) []attribute.KeyValue {
	return []attribute.KeyValue{
		attribute.Int64("attachment_id", attachment.ID),
		attribute.Int64("attachment_repo_id", attachment.RepoID),
		attribute.Int64("api_attachment_issue_id", attachment.IssueID),
		attribute.Int64("api_attachment_comment_id", attachment.CommentID),
		attribute.Int64("attachment_size_stored", attachment.Size),
	}
}

// triState is -1 for a field the request left out, else 0 or 1.
func triState(v *bool) int {
	switch {
	case v == nil:
		return -1
	case *v:
		return 1
	}
	return 0
}

// labelRowFacts is the label as stored now, read back by id.
func labelRowFacts(ctx *context.APIContext, id int64) []attribute.KeyValue {
	l, err := issues_model.GetLabelInRepoByID(ctx, ctx.Repo.Repository.ID, id)
	if err != nil {
		return nil
	}
	return []attribute.KeyValue{
		attribute.Int64("label_id", l.ID),
		attribute.Int64("api_object_repo_id", l.RepoID),
		attribute.Int("api_label_name_length_stored", runeLen(l.Name)),
		attribute.String("api_label_color_stored", l.Color),
		attribute.Bool("api_label_exclusive_stored", l.Exclusive),
		attribute.Bool("api_label_archived_stored", l.IsArchived()),
	}
}

// milestoneRowFacts is the milestone as stored now, read back by id.
func milestoneRowFacts(ctx *context.APIContext, id int64) []attribute.KeyValue {
	m, err := issues_model.GetMilestoneByRepoID(ctx, ctx.Repo.Repository.ID, id)
	if err != nil {
		return nil
	}
	return []attribute.KeyValue{
		attribute.Int64("milestone_id", m.ID),
		attribute.Int64("api_object_repo_id", m.RepoID),
		attribute.Int("api_milestone_title_length_stored", runeLen(m.Name)),
		attribute.Int("api_milestone_description_length_stored", runeLen(m.Content)),
		attribute.Bool("milestone_is_closed", m.IsClosed),
		attribute.Int64("api_milestone_deadline_after", int64(m.DeadlineUnix)),
	}
}

func runeLen(s string) int { return utf8.RuneCountInString(s) }

// distinctNames counts the non-empty names, ignoring case.
func distinctNames(names ...string) int {
	seen := make(map[string]struct{}, len(names))
	for _, n := range names {
		if n = strings.ToLower(strings.TrimSpace(n)); n != "" {
			seen[n] = struct{}{}
		}
	}
	return len(seen)
}

func distinctIDs(ids []int64) int {
	seen := make(map[int64]struct{}, len(ids))
	for _, id := range ids {
		seen[id] = struct{}{}
	}
	return len(seen)
}

// issueListState is the state an issue list applied.
func issueListState(isClosed optional.Option[bool]) string {
	switch {
	case !isClosed.Has():
		return "all"
	case isClosed.Value():
		return "closed"
	}
	return "open"
}

// repoIssueCounters are the open and closed counts the repository's own counters hold for the kind listed.
func repoIssueCounters(repo *repo_model.Repository, isPull optional.Option[bool]) (open, closed int) {
	switch {
	case !isPull.Has():
		return repo.NumOpenIssues + repo.NumOpenPulls, repo.NumClosedIssues + repo.NumClosedPulls
	case isPull.Value():
		return repo.NumOpenPulls, repo.NumClosedPulls
	}
	return repo.NumOpenIssues, repo.NumClosedIssues
}

func unitReadable(ctx *context.APIContext, t unit.Type) bool {
	return ctx.Repo.Permission.CanRead(t)
}
