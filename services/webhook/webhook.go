// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package webhook

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"gitea.dev/models/db"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	webhook_model "gitea.dev/models/webhook"
	"gitea.dev/modules/git"
	"gitea.dev/modules/glob"
	"gitea.dev/modules/graceful"
	"gitea.dev/modules/log"
	"gitea.dev/modules/logika"
	"gitea.dev/modules/optional"
	"gitea.dev/modules/queue"
	"gitea.dev/modules/setting"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/util"
	webhook_module "gitea.dev/modules/webhook"
)

type Requester func(context.Context, *webhook_model.Webhook, *webhook_model.HookTask) (req *http.Request, body []byte, err error)

var webhookRequesters = map[webhook_module.HookType]Requester{}

func RegisterWebhookRequester(hookType webhook_module.HookType, requester Requester) {
	webhookRequesters[hookType] = requester
}

// IsValidHookTaskType returns true if a webhook registered
func IsValidHookTaskType(name string) bool {
	if name == webhook_module.GITEA || name == webhook_module.GOGS {
		return true
	}
	_, ok := webhookRequesters[name]
	return ok
}

// hookQueue is a global queue of web hooks
var hookQueue *queue.WorkerPoolQueue[int64]

// getPayloadRef returns the full ref name for hook event, if applicable.
func getPayloadRef(p api.Payloader) git.RefName {
	switch pp := p.(type) {
	case *api.CreatePayload:
		switch pp.RefType {
		case "branch":
			return git.RefNameFromBranch(pp.Ref)
		case "tag":
			return git.RefNameFromTag(pp.Ref)
		}
	case *api.DeletePayload:
		switch pp.RefType {
		case "branch":
			return git.RefNameFromBranch(pp.Ref)
		case "tag":
			return git.RefNameFromTag(pp.Ref)
		}
	case *api.PushPayload:
		return git.RefName(pp.Ref)
	}
	return ""
}

// EventSource represents the source of a webhook action. Repository and/or Owner must be set.
type EventSource struct {
	Repository *repo_model.Repository
	Owner      *user_model.User
}

// handle delivers hook tasks
func handler(items ...int64) []int64 {
	ctx := graceful.GetManager().HammerContext()

	for _, taskID := range items {
		task, err := webhook_model.GetHookTaskByID(ctx, taskID)
		if err != nil {
			if errors.Is(err, util.ErrNotExist) {
				log.Warn("GetHookTaskByID[%d] warn: %v", taskID, err)
			} else {
				log.Error("GetHookTaskByID[%d] failed: %v", taskID, err)
			}
			continue
		}

		if task.IsDelivered {
			// Already delivered in the meantime
			log.Trace("Task[%d] has already been delivered", task.ID)
			continue
		}

		if err := Deliver(ctx, task); err != nil {
			log.Error("Unable to deliver webhook task[%d]: %v", task.ID, err)
		}
	}

	return nil
}

func enqueueHookTask(taskID int64) error {
	err := hookQueue.Push(taskID)
	if err != nil && err != queue.ErrAlreadyInQueue {
		return err
	}
	return nil
}

func checkBranchFilter(branchFilter string, ref git.RefName) bool {
	if branchFilter == "" || branchFilter == "*" || branchFilter == "**" {
		return true
	}

	g, err := glob.Compile(branchFilter)
	if err != nil {
		// should not really happen as BranchFilter is validated
		log.Debug("checkBranchFilter failed to compile filer %q, err: %s", branchFilter, err)
		return false
	}

	if ref.IsBranch() && g.Match(ref.BranchName()) {
		return true
	}
	return g.Match(ref.String())
}

// PrepareTestWebhook always creates and enqueues a hook task for manual testing.
// Unlike PrepareWebhook, it ignores event subscriptions and branch filters so the
// Test Push Event control can verify delivery even when those gates would suppress
// a real event.
func PrepareTestWebhook(ctx context.Context, w *webhook_model.Webhook, event webhook_module.HookEventType, p api.Payloader) (err error) {
	ctx, span := startPrepareSpan(ctx, w, event, p, true)
	outcome, taskID := "skipped_disabled", int64(0)
	defer func() { endPrepareSpan(span, outcome, taskID) }()

	if setting.DisableWebhooks {
		return nil
	}

	outcome = "failed_payload"
	payload, err := p.JSONPayload()
	if err != nil {
		err = fmt.Errorf("JSONPayload for %s: %w", event, err)
		logika.Fail(span, err)
		return err
	}

	outcome = "failed_create_task"
	task, err := webhook_model.CreateHookTask(ctx, &webhook_model.HookTask{
		HookID:         w.ID,
		PayloadContent: string(payload),
		EventType:      event,
		PayloadVersion: 2,
	})
	if err != nil {
		err = fmt.Errorf("CreateHookTask for %s: %w", event, err)
		logika.Fail(span, err)
		return err
	}
	taskID = task.ID

	outcome = "failed_enqueue"
	if err = enqueueHookTask(task.ID); err != nil {
		logika.Fail(span, err)
		return err
	}
	outcome = "queued"
	return nil
}

func startPrepareSpan(ctx context.Context, w *webhook_model.Webhook, event webhook_module.HookEventType, p api.Payloader, isTest bool) (context.Context, trace.Span) {
	attrs := []attribute.KeyValue{
		attribute.Int64("webhook_id", w.ID),
		attribute.String("webhook_type", string(w.Type)),
		attribute.String("webhook_event_type", string(event)),
		attribute.Bool("webhook_is_test", isTest),
		attribute.Bool("webhook_subscribed", w.HasEvent(event)),
		attribute.String("webhook_branch_filter", w.BranchFilter),
		attribute.String("webhook_payload_ref", string(getPayloadRef(p))),
	}
	if pushEvent, ok := p.(*api.PushPayload); ok {
		attrs = append(attrs, attribute.Int("webhook_payload_commits", len(pushEvent.Commits)))
	}
	return logika.Tracer.Start(ctx, "webhook_prepare", trace.WithAttributes(attrs...))
}

func endPrepareSpan(span trace.Span, outcome string, taskID int64) {
	span.SetAttributes(attribute.String("outcome", outcome))
	if taskID != 0 {
		span.SetAttributes(attribute.Int64("webhook_task_id", taskID))
	}
	span.End()
}

// PrepareWebhook creates a hook task and enqueues it for processing.
// The payload is saved as-is. The adjustments depending on the webhook type happen
// right before delivery, in the [Deliver] method.
func PrepareWebhook(ctx context.Context, w *webhook_model.Webhook, event webhook_module.HookEventType, p api.Payloader) error {
	_, err := prepareWebhook(ctx, w, event, p)
	return err
}

func prepareWebhook(ctx context.Context, w *webhook_model.Webhook, event webhook_module.HookEventType, p api.Payloader) (outcome string, err error) {
	ctx, span := startPrepareSpan(ctx, w, event, p, false)
	outcome = "skipped_disabled"
	taskID := int64(0)
	defer func() { endPrepareSpan(span, outcome, taskID) }()

	// Skip sending if webhooks are disabled.
	if setting.DisableWebhooks {
		return outcome, nil
	}

	outcome = "skipped_event"
	if !w.HasEvent(event) {
		return outcome, nil
	}

	// Avoid sending "0 new commits" to non-integration relevant webhooks (e.g. slack, discord, etc.).
	// Integration webhooks (e.g. drone) still receive the required data.
	if pushEvent, ok := p.(*api.PushPayload); ok &&
		w.Type != webhook_module.GITEA && w.Type != webhook_module.GOGS &&
		len(pushEvent.Commits) == 0 {
		outcome = "skipped_empty_push"
		return outcome, nil
	}

	// If payload has no associated branch (e.g. it's a new tag, issue, etc.), branch filter has no effect.
	if ref := getPayloadRef(p); ref != "" {
		// Check the payload's git ref against the webhook's branch filter.
		if !checkBranchFilter(w.BranchFilter, ref) {
			outcome = "skipped_branch_filter"
			return outcome, nil
		}
	}

	outcome = "failed_payload"
	payload, err := p.JSONPayload()
	if err != nil {
		err = fmt.Errorf("JSONPayload for %s: %w", event, err)
		logika.Fail(span, err)
		return outcome, err
	}

	outcome = "failed_create_task"
	task, err := webhook_model.CreateHookTask(ctx, &webhook_model.HookTask{
		HookID:         w.ID,
		PayloadContent: string(payload),
		EventType:      event,
		PayloadVersion: 2,
	})
	if err != nil {
		err = fmt.Errorf("CreateHookTask for %s: %w", event, err)
		logika.Fail(span, err)
		return outcome, err
	}
	taskID = task.ID

	outcome = "failed_enqueue"
	if err = enqueueHookTask(task.ID); err != nil {
		logika.Fail(span, err)
		return outcome, err
	}
	outcome = "queued"
	return outcome, nil
}

// PrepareWebhooks adds new webhooks to task queue for given payload.
func PrepareWebhooks(ctx context.Context, source EventSource, event webhook_module.HookEventType, p api.Payloader) (err error) {
	ctx, span := logika.Tracer.Start(ctx, "webhook_dispatch", trace.WithAttributes(
		attribute.String("webhook_event_type", string(event)),
	))
	outcome := "failed_list_hooks"
	var found, queued, skipped, failed int
	defer func() {
		span.SetAttributes(
			attribute.String("outcome", outcome),
			attribute.Int("webhook_hooks_found", found),
			attribute.Int("webhook_hooks_queued", queued),
			attribute.Int("webhook_hooks_skipped", skipped),
			attribute.Int("webhook_hooks_failed", failed),
			attribute.Int("webhook_hooks_not_attempted", found-queued-skipped-failed),
		)
		span.End()
	}()

	owner := source.Owner

	var ws []*webhook_model.Webhook

	if source.Repository != nil {
		span.SetAttributes(attribute.Int64("repo_id", source.Repository.ID))
		repoHooks, err := db.Find[webhook_model.Webhook](ctx, webhook_model.ListWebhookOptions{
			RepoID:   source.Repository.ID,
			IsActive: optional.Some(true),
		})
		if err != nil {
			err = fmt.Errorf("ListWebhooksByOpts: %w", err)
			logika.Fail(span, err)
			return err
		}
		ws = append(ws, repoHooks...)

		owner = source.Repository.MustOwner(ctx)
	}

	// append additional webhooks of a user or organization
	if owner != nil {
		span.SetAttributes(attribute.Int64("owner_id", owner.ID))
		ownerHooks, err := db.Find[webhook_model.Webhook](ctx, webhook_model.ListWebhookOptions{
			OwnerID:  owner.ID,
			IsActive: optional.Some(true),
		})
		if err != nil {
			err = fmt.Errorf("ListWebhooksByOpts: %w", err)
			logika.Fail(span, err)
			return err
		}
		ws = append(ws, ownerHooks...)
	}

	// Add any admin-defined system webhooks
	systemHooks, err := webhook_model.GetSystemWebhooks(ctx, optional.Some(true))
	if err != nil {
		err = fmt.Errorf("GetSystemWebhooks: %w", err)
		logika.Fail(span, err)
		return err
	}
	ws = append(ws, systemHooks...)
	found = len(ws)

	if len(ws) == 0 {
		outcome = "no_hooks"
		return nil
	}

	outcome = "dispatched"
	for _, w := range ws {
		hookOutcome, err := prepareWebhook(ctx, w, event, p)
		if err != nil {
			failed++
			outcome = "stopped_on_failure"
			return err
		}
		if hookOutcome == "queued" {
			queued++
		} else {
			skipped++
		}
	}
	return nil
}

// ReplayHookTask replays a webhook task
func ReplayHookTask(ctx context.Context, w *webhook_model.Webhook, uuid string) error {
	task, err := webhook_model.ReplayHookTask(ctx, w.ID, uuid)
	if err != nil {
		return err
	}

	return enqueueHookTask(task.ID)
}
