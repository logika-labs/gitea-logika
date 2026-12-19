// Copyright 2024 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package automerge

import (
	"context"

	git_model "gitea.dev/models/git"
	issues_model "gitea.dev/models/issues"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/log"
	"gitea.dev/modules/repository"
	"gitea.dev/services/automergequeue"
	notify_service "gitea.dev/services/notify"
	pull_service "gitea.dev/services/pull"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

type automergeNotifier struct {
	notify_service.NullNotifier
}

var _ notify_service.Notifier = &automergeNotifier{}

// NewNotifier create a new automergeNotifier notifier
func NewNotifier() notify_service.Notifier {
	return &automergeNotifier{}
}

func reviewTypeName(t issues_model.ReviewType) string {
	switch t {
	case issues_model.ReviewTypePending:
		return "pending"
	case issues_model.ReviewTypeApprove:
		return "approve"
	case issues_model.ReviewTypeComment:
		return "comment"
	case issues_model.ReviewTypeReject:
		return "reject"
	case issues_model.ReviewTypeRequest:
		return "request"
	}
	return "unknown"
}

// endTrigger closes a pull_auto_merge_trigger span with the pulls it queued for a recheck
func endTrigger(span trace.Span, err error, outcome string, queued int) {
	if err != nil {
		outcome = "failed"
		failSpan(span, err)
	}
	span.SetAttributes(attribute.String("outcome", outcome), attribute.Int("pulls_queued", queued))
	span.End()
}

func (n *automergeNotifier) PullRequestReview(ctx context.Context, pr *issues_model.PullRequest, review *issues_model.Review, comment *issues_model.Comment, mentions []*user_model.User) {
	ctx, span := tracer.Start(ctx, "pull_auto_merge_trigger", trace.WithAttributes(
		attribute.String("auto_merge_trigger", "review"),
		attribute.Int64("pull_id", pr.ID),
		attribute.String("review_type", reviewTypeName(review.Type)),
	))
	// as a missing / blocking reviews could have blocked a pending automerge let's recheck
	if review.Type == issues_model.ReviewTypeApprove {
		automergequeue.StartAutoMergeCheckByPullHead(ctx, pr)
		endTrigger(span, nil, "queued", 1)
		return
	}
	endTrigger(span, nil, "skipped", 0)
}

func (n *automergeNotifier) PullReviewDismiss(ctx context.Context, doer *user_model.User, review *issues_model.Review, comment *issues_model.Comment) {
	ctx, span := tracer.Start(ctx, "pull_auto_merge_trigger", trace.WithAttributes(
		attribute.String("auto_merge_trigger", "review_dismiss"),
		attribute.String("review_type", reviewTypeName(review.Type)),
	))
	if err := review.LoadIssue(ctx); err != nil {
		log.Error("LoadIssue: %v", err)
		endTrigger(span, err, "", 0)
		return
	}
	if err := review.Issue.LoadPullRequest(ctx); err != nil {
		log.Error("LoadPullRequest: %v", err)
		endTrigger(span, err, "", 0)
		return
	}
	span.SetAttributes(attribute.Int64("pull_id", review.Issue.PullRequest.ID))
	// as reviews could have blocked a pending automerge let's recheck
	automergequeue.StartAutoMergeCheckByPullHead(ctx, review.Issue.PullRequest)
	endTrigger(span, nil, "queued", 1)
}

func (n *automergeNotifier) CreateCommitStatus(ctx context.Context, repo *repo_model.Repository, commit *repository.PushCommit, sender *user_model.User, status *git_model.CommitStatus) {
	ctx, span := tracer.Start(ctx, "pull_auto_merge_trigger", trace.WithAttributes(
		attribute.String("auto_merge_trigger", "commit_status"),
		attribute.Int64("repo_id", repo.ID),
		attribute.String("commit_sha", commit.Sha1),
		attribute.String("commit_status_state", string(status.State)),
	))
	if !status.State.IsSuccess() {
		endTrigger(span, nil, "skipped", 0)
		return
	}

	pulls, err := pull_service.GetMergeablePullRequestsByHeadCommitID(ctx, repo, commit.Sha1)
	if err != nil {
		log.Error("GetMergeablePullRequestsByHeadCommitID: %v", err)
		endTrigger(span, err, "", 0)
		return
	}
	var otherRepo, notOpen int
	for _, pr := range pulls {
		if pr.BaseRepoID != repo.ID && pr.HeadRepoID != repo.ID {
			otherRepo++
		}
		if pr.HasMerged || pr.Issue == nil || pr.Issue.IsClosed {
			notOpen++
		}
	}
	span.SetAttributes(attribute.Int("pulls_found", len(pulls)), attribute.Int("pulls_found_other_repo", otherRepo), attribute.Int("pulls_found_not_open", notOpen))
	for _, pr := range pulls {
		automergequeue.StartAutoMergeCheckByPullHead(ctx, pr)
	}
	endTrigger(span, nil, "queued", len(pulls))
}
