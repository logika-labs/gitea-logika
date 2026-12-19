// Copyright 2018 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package uinotification

import (
	"context"
	"errors"

	activities_model "gitea.dev/models/activities"
	"gitea.dev/models/db"
	issues_model "gitea.dev/models/issues"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/container"
	"gitea.dev/modules/graceful"
	"gitea.dev/modules/log"
	"gitea.dev/modules/queue"
	notify_service "gitea.dev/services/notify"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/services/uinotification")

type (
	notificationService struct {
		notify_service.NullNotifier
		issueQueue *queue.WorkerPoolQueue[issueNotificationOpts]
	}

	issueNotificationOpts struct {
		IssueID              int64
		CommentID            int64
		NotificationAuthorID int64
		ReceiverID           int64 // 0 -- ALL Watcher
	}

	enqueueRequest struct {
		trigger  string
		issueID  int64
		authorID int64
		mentions int
		items    []issueNotificationOpts
		err      error
		attrs    []attribute.KeyValue
	}
)

func Init() error {
	notify_service.RegisterNotifier(NewNotifier())

	return nil
}

var _ notify_service.Notifier = &notificationService{}

// NewNotifier create a new notificationService notifier
func NewNotifier() notify_service.Notifier {
	ns := &notificationService{}
	ns.issueQueue = queue.CreateSimpleQueue(graceful.GetManager().ShutdownContext(), "notification-service", handler)
	if ns.issueQueue == nil {
		log.Fatal("Unable to create notification-service queue")
	}
	return ns
}

func handler(items ...issueNotificationOpts) []issueNotificationOpts {
	ctx := graceful.GetManager().ShutdownContext()
	for _, opts := range items {
		handleItem(ctx, opts)
	}
	return nil
}

func handleItem(ctx context.Context, opts issueNotificationOpts) {
	ctx, span := tracer.Start(ctx, "ui_notify_handle", trace.WithAttributes(
		attribute.Int64("issue_id", opts.IssueID),
		attribute.Int64("comment_id", opts.CommentID),
		attribute.Int64("actor_id", opts.NotificationAuthorID),
		attribute.Int64("notification_receiver_id", opts.ReceiverID),
	))
	outcome := "failed"
	defer func() {
		span.SetAttributes(attribute.String("outcome", outcome))
		span.End()
	}()
	notifiedIDs, err := activities_model.CreateOrUpdateIssueNotifications(ctx, opts.IssueID, opts.CommentID, opts.NotificationAuthorID, opts.ReceiverID)
	if err != nil {
		// the issue can be gone by now, e.g. its repository was deleted
		if issues_model.IsErrIssueNotExist(err) {
			outcome = "skipped_issue_gone"
			return
		}
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		log.Error("Unable to create issue notification: %v", err)
		return
	}
	outcome = "done"
	span.SetAttributes(attribute.Int64("ui_notify_count_changes", int64(len(notifiedIDs))))
	for _, userID := range notifiedIDs {
		notify_service.NotificationCountChange(ctx, userID)
	}
}

// enqueue pushes one notifier call's items, logged as one unit whatever the number of receivers.
func (ns *notificationService) enqueue(ctx context.Context, req enqueueRequest) {
	_, span := tracer.Start(ctx, "ui_notify_enqueue", trace.WithAttributes(
		attribute.String("ui_notify_trigger", req.trigger),
		attribute.Int64("issue_id", req.issueID),
		attribute.Int64("actor_id", req.authorID),
		attribute.Int64("ui_notify_mentions", int64(req.mentions)),
	), trace.WithAttributes(req.attrs...))
	err := req.err
	pushFailed, targeted := 0, 0
	if err == nil {
		for _, opts := range req.items {
			if opts.ReceiverID != 0 {
				targeted++
			}
			if pushErr := ns.issueQueue.Push(opts); pushErr != nil {
				pushFailed++
				err = errors.Join(err, pushErr)
			}
		}
	}
	outcome := "queued"
	switch {
	case err != nil:
		outcome = "failed"
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	case len(req.items) == 0:
		outcome = "skipped"
	}
	span.SetAttributes(
		attribute.Int64("ui_notify_items", int64(len(req.items))),
		attribute.Int64("ui_notify_targeted", int64(targeted)),
		attribute.Int64("ui_notify_push_failed", int64(pushFailed)),
		attribute.String("outcome", outcome),
	)
	span.End()
}

func (ns *notificationService) Run() {
	go graceful.GetManager().RunWithCancel(ns.issueQueue) // TODO: using "go" here doesn't seem right, just leave it as old code
}

func (ns *notificationService) CreateIssueComment(ctx context.Context, doer *user_model.User, repo *repo_model.Repository,
	issue *issues_model.Issue, comment *issues_model.Comment, mentions []*user_model.User,
) {
	opts := issueNotificationOpts{
		IssueID:              issue.ID,
		NotificationAuthorID: doer.ID,
	}
	if comment != nil {
		opts.CommentID = comment.ID
	}
	items := []issueNotificationOpts{opts}
	for _, mention := range mentions {
		opts := issueNotificationOpts{
			IssueID:              issue.ID,
			NotificationAuthorID: doer.ID,
			ReceiverID:           mention.ID,
		}
		if comment != nil {
			opts.CommentID = comment.ID
		}
		items = append(items, opts)
	}
	ns.enqueue(ctx, enqueueRequest{trigger: "comment", issueID: issue.ID, authorID: doer.ID, mentions: len(mentions), items: items})
}

func (ns *notificationService) NewIssue(ctx context.Context, issue *issues_model.Issue, mentions []*user_model.User) {
	items := []issueNotificationOpts{{
		IssueID:              issue.ID,
		NotificationAuthorID: issue.Poster.ID,
	}}
	for _, mention := range mentions {
		items = append(items, issueNotificationOpts{
			IssueID:              issue.ID,
			NotificationAuthorID: issue.Poster.ID,
			ReceiverID:           mention.ID,
		})
	}
	ns.enqueue(ctx, enqueueRequest{trigger: "new_issue", issueID: issue.ID, authorID: issue.Poster.ID, mentions: len(mentions), items: items})
}

func (ns *notificationService) IssueChangeStatus(ctx context.Context, doer *user_model.User, commitID string, issue *issues_model.Issue, actionComment *issues_model.Comment, isClosed bool) {
	ns.enqueue(ctx, enqueueRequest{trigger: "status_changed", issueID: issue.ID, authorID: doer.ID, items: []issueNotificationOpts{{
		IssueID:              issue.ID,
		NotificationAuthorID: doer.ID,
		CommentID:            actionComment.ID,
	}}})
}

func (ns *notificationService) IssueChangeTitle(ctx context.Context, doer *user_model.User, issue *issues_model.Issue, oldTitle string) {
	req := enqueueRequest{trigger: "title_changed", issueID: issue.ID, authorID: doer.ID}
	if err := issue.LoadPullRequest(ctx); err != nil {
		log.Error("issue.LoadPullRequest: %v", err)
		req.err = err
		ns.enqueue(ctx, req)
		return
	}
	wipBefore := issues_model.HasWorkInProgressPrefix(oldTitle)
	req.attrs = []attribute.KeyValue{
		attribute.Bool("issue_is_pull", issue.IsPull),
		attribute.Bool("ui_notify_wip_before", wipBefore),
	}
	if !issue.IsPull || !wipBefore {
		ns.enqueue(ctx, req)
		return
	}
	wipAfter := issue.PullRequest.IsWorkInProgress(ctx)
	req.attrs = append(req.attrs, attribute.Bool("ui_notify_wip_after", wipAfter))
	if !wipAfter {
		req.items = []issueNotificationOpts{{
			IssueID:              issue.ID,
			NotificationAuthorID: doer.ID,
		}}
	}
	ns.enqueue(ctx, req)
}

func (ns *notificationService) MergePullRequest(ctx context.Context, doer *user_model.User, pr *issues_model.PullRequest) {
	ns.enqueue(ctx, enqueueRequest{trigger: "merged", issueID: pr.Issue.ID, authorID: doer.ID, items: []issueNotificationOpts{{
		IssueID:              pr.Issue.ID,
		NotificationAuthorID: doer.ID,
	}}})
}

func (ns *notificationService) AutoMergePullRequest(ctx context.Context, doer *user_model.User, pr *issues_model.PullRequest) {
	ns.MergePullRequest(ctx, doer, pr)
}

func (ns *notificationService) NewPullRequest(ctx context.Context, pr *issues_model.PullRequest, mentions []*user_model.User) {
	req := enqueueRequest{trigger: "new_pull", issueID: pr.IssueID, mentions: len(mentions)}
	defer func() { ns.enqueue(ctx, req) }()
	if err := pr.LoadIssue(ctx); err != nil {
		log.Error("Unable to load issue: %d for pr: %d: Error: %v", pr.IssueID, pr.ID, err)
		req.err = err
		return
	}
	req.authorID = pr.Issue.PosterID
	toNotify := make(container.Set[int64], 32)
	repoWatchers, err := repo_model.GetRepoWatchersIDs(ctx, pr.Issue.RepoID, repo_model.WatchPullRequests)
	if err != nil {
		log.Error("GetRepoWatchersIDs: %v", err)
		req.err = err
		return
	}
	for _, id := range repoWatchers {
		toNotify.Add(id)
	}
	issueParticipants, err := issues_model.GetParticipantsIDsByIssueID(ctx, pr.IssueID)
	if err != nil {
		log.Error("GetParticipantsIDsByIssueID: %v", err)
		req.err = err
		return
	}
	for _, id := range issueParticipants {
		toNotify.Add(id)
	}
	delete(toNotify, pr.Issue.PosterID)
	authorMentioned := false
	for _, mention := range mentions {
		toNotify.Add(mention.ID)
		authorMentioned = authorMentioned || mention.ID == pr.Issue.PosterID
	}
	req.attrs = []attribute.KeyValue{
		attribute.Int64("ui_notify_watchers", int64(len(repoWatchers))),
		attribute.Int64("ui_notify_participants", int64(len(issueParticipants))),
		attribute.Bool("ui_notify_author_mentioned", authorMentioned),
		attribute.Bool("ui_notify_author_targeted", toNotify.Contains(pr.Issue.PosterID)),
	}
	for receiverID := range toNotify {
		req.items = append(req.items, issueNotificationOpts{
			IssueID:              pr.Issue.ID,
			NotificationAuthorID: pr.Issue.PosterID,
			ReceiverID:           receiverID,
		})
	}
}

func (ns *notificationService) PullRequestReview(ctx context.Context, pr *issues_model.PullRequest, r *issues_model.Review, c *issues_model.Comment, mentions []*user_model.User) {
	opts := issueNotificationOpts{
		IssueID:              pr.Issue.ID,
		NotificationAuthorID: r.Reviewer.ID,
	}
	if c != nil {
		opts.CommentID = c.ID
	}
	items := []issueNotificationOpts{opts}
	for _, mention := range mentions {
		opts := issueNotificationOpts{
			IssueID:              pr.Issue.ID,
			NotificationAuthorID: r.Reviewer.ID,
			ReceiverID:           mention.ID,
		}
		if c != nil {
			opts.CommentID = c.ID
		}
		items = append(items, opts)
	}
	ns.enqueue(ctx, enqueueRequest{trigger: "review", issueID: pr.Issue.ID, authorID: r.Reviewer.ID, mentions: len(mentions), items: items})
}

func (ns *notificationService) PullRequestCodeComment(ctx context.Context, pr *issues_model.PullRequest, c *issues_model.Comment, mentions []*user_model.User) {
	var items []issueNotificationOpts
	for _, mention := range mentions {
		items = append(items, issueNotificationOpts{
			IssueID:              pr.Issue.ID,
			NotificationAuthorID: c.Poster.ID,
			CommentID:            c.ID,
			ReceiverID:           mention.ID,
		})
	}
	ns.enqueue(ctx, enqueueRequest{trigger: "code_comment", issueID: pr.Issue.ID, authorID: c.Poster.ID, mentions: len(mentions), items: items})
}

func (ns *notificationService) PullRequestPushCommits(ctx context.Context, doer *user_model.User, pr *issues_model.PullRequest, comment *issues_model.Comment) {
	ns.enqueue(ctx, enqueueRequest{trigger: "push_commits", issueID: pr.IssueID, authorID: doer.ID, items: []issueNotificationOpts{{
		IssueID:              pr.IssueID,
		NotificationAuthorID: doer.ID,
		CommentID:            comment.ID,
	}}})
}

func (ns *notificationService) PullReviewDismiss(ctx context.Context, doer *user_model.User, review *issues_model.Review, comment *issues_model.Comment) {
	ns.enqueue(ctx, enqueueRequest{trigger: "review_dismissed", issueID: review.IssueID, authorID: doer.ID, items: []issueNotificationOpts{{
		IssueID:              review.IssueID,
		NotificationAuthorID: doer.ID,
		CommentID:            comment.ID,
	}}})
}

func (ns *notificationService) IssueChangeAssignee(ctx context.Context, doer *user_model.User, issue *issues_model.Issue, assignee *user_model.User, removed bool, comment *issues_model.Comment) {
	req := enqueueRequest{trigger: "assignee_changed", issueID: issue.ID, authorID: doer.ID, attrs: []attribute.KeyValue{
		attribute.Bool("ui_notify_removed", removed),
		attribute.Bool("ui_notify_receiver_is_actor", doer.ID == assignee.ID),
	}}
	if !removed && doer.ID != assignee.ID {
		opts := issueNotificationOpts{
			IssueID:              issue.ID,
			NotificationAuthorID: doer.ID,
			ReceiverID:           assignee.ID,
		}

		if comment != nil {
			opts.CommentID = comment.ID
		}

		req.items = []issueNotificationOpts{opts}
	}
	ns.enqueue(ctx, req)
}

func (ns *notificationService) PullRequestReviewRequest(ctx context.Context, doer *user_model.User, issue *issues_model.Issue, reviewer *user_model.User, isRequest bool, comment *issues_model.Comment) {
	req := enqueueRequest{trigger: "review_requested", issueID: issue.ID, authorID: doer.ID, attrs: []attribute.KeyValue{
		attribute.Bool("ui_notify_removed", !isRequest),
	}}
	if isRequest {
		opts := issueNotificationOpts{
			IssueID:              issue.ID,
			NotificationAuthorID: doer.ID,
			ReceiverID:           reviewer.ID,
		}

		if comment != nil {
			opts.CommentID = comment.ID
		}

		req.items = []issueNotificationOpts{opts}
	}
	ns.enqueue(ctx, req)
}

func (ns *notificationService) RepoPendingTransfer(ctx context.Context, doer, newOwner *user_model.User, repo *repo_model.Repository) {
	err := db.WithTx(ctx, func(ctx context.Context) error {
		return activities_model.CreateRepoTransferNotification(ctx, doer, newOwner, repo)
	})
	if err != nil {
		log.Error("CreateRepoTransferNotification: %v", err)
	}
}
