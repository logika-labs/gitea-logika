// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package webhook

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"gitea.dev/models/db"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	webhook_model "gitea.dev/models/webhook"
	"gitea.dev/modules/git"
	"gitea.dev/modules/glob"
	"gitea.dev/modules/graceful"
	"gitea.dev/modules/log"
	"gitea.dev/modules/optional"
	"gitea.dev/modules/queue"
	"gitea.dev/modules/setting"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/util"
	webhook_module "gitea.dev/modules/webhook"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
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
				skipDelivery(ctx, taskID, "skipped_task_missing", nil)
			} else {
				log.Error("GetHookTaskByID[%d] failed: %v", taskID, err)
				skipDelivery(ctx, taskID, "failed", err)
			}
			continue
		}

		if task.IsDelivered {
			// Already delivered in the meantime
			log.Trace("Task[%d] has already been delivered", task.ID)
			skipDelivery(ctx, taskID, "skipped_already_delivered", nil)
			continue
		}

		if err := Deliver(ctx, task); err != nil {
			log.Warn("Unable to deliver webhook task[%d]: %v", task.ID, err) // our own failures fail the webhook_deliver span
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
	ctx, span := tracer.Start(ctx, "webhook_test_prepare", trace.WithAttributes(
		attribute.Int64("hook_id", w.ID),
		attribute.String("hook_event", string(event)),
		attribute.Bool("webhooks_disabled", setting.DisableWebhooks),
	))
	outcome := "failed"
	defer func() {
		span.SetAttributes(attribute.String("outcome", outcome))
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()
	if setting.DisableWebhooks {
		outcome = "skipped_webhooks_disabled"
		return nil
	}

	payload, err := p.JSONPayload()
	if err != nil {
		return fmt.Errorf("JSONPayload for %s: %w", event, err)
	}

	task, err := webhook_model.CreateHookTask(ctx, &webhook_model.HookTask{
		HookID:         w.ID,
		PayloadContent: string(payload),
		EventType:      event,
		PayloadVersion: 2,
	})
	if err != nil {
		return fmt.Errorf("CreateHookTask for %s: %w", event, err)
	}
	span.SetAttributes(attribute.Int64("hook_task_id", task.ID))

	if err = enqueueHookTask(task.ID); err != nil {
		return err
	}
	outcome = "task_created"
	return nil
}

// PrepareWebhook creates a hook task and enqueues it for processing.
// The payload is saved as-is. The adjustments depending on the webhook type happen
// right before delivery, in the [Deliver] method.
func PrepareWebhook(ctx context.Context, w *webhook_model.Webhook, event webhook_module.HookEventType, p api.Payloader) error {
	_, err := prepareWebhook(ctx, w, event, p)
	return err
}

func hookEventsMode(w *webhook_model.Webhook) string {
	switch {
	case w.SendEverything:
		return "send_everything"
	case w.PushOnly:
		return "push_only"
	}
	return "choose_events"
}

// prepareWebhook returns its decision for the hook, logged by PrepareWebhooks
func prepareWebhook(ctx context.Context, w *webhook_model.Webhook, event webhook_module.HookEventType, p api.Payloader) (string, error) {
	// Skip sending if webhooks are disabled.
	if setting.DisableWebhooks {
		return "skipped_webhooks_disabled", nil
	}

	if !w.HasEvent(event) {
		return "skipped_event", nil
	}

	// Avoid sending "0 new commits" to non-integration relevant webhooks (e.g. slack, discord, etc.).
	// Integration webhooks (e.g. drone) still receive the required data.
	if pushEvent, ok := p.(*api.PushPayload); ok &&
		w.Type != webhook_module.GITEA && w.Type != webhook_module.GOGS &&
		len(pushEvent.Commits) == 0 {
		return "skipped_empty_push", nil
	}

	// If payload has no associated branch (e.g. it's a new tag, issue, etc.), branch filter has no effect.
	if ref := getPayloadRef(p); ref != "" {
		// Check the payload's git ref against the webhook's branch filter.
		if !checkBranchFilter(w.BranchFilter, ref) {
			return "skipped_branch", nil
		}
	}

	payload, err := p.JSONPayload()
	if err != nil {
		return "failed", fmt.Errorf("JSONPayload for %s: %w", event, err)
	}

	task, err := webhook_model.CreateHookTask(ctx, &webhook_model.HookTask{
		HookID:         w.ID,
		PayloadContent: string(payload),
		EventType:      event,
		PayloadVersion: 2,
	})
	if err != nil {
		return "failed", fmt.Errorf("CreateHookTask for %s: %w", event, err)
	}

	if err := enqueueHookTask(task.ID); err != nil {
		return "failed", err
	}
	return "task_created", nil
}

// PrepareWebhooks adds new webhooks to task queue for given payload.
func PrepareWebhooks(ctx context.Context, source EventSource, event webhook_module.HookEventType, p api.Payloader) (err error) {
	ctx, span := tracer.Start(ctx, "webhook_prepare", trace.WithAttributes(
		attribute.String("hook_event", string(event)),
	))
	hooksFound, tasksCreated := 0, 0
	defer func() {
		span.SetAttributes(attribute.Int64("hooks_found", int64(hooksFound)), attribute.Int64("hook_tasks_created", int64(tasksCreated)))
		outcome := util.Iif(hooksFound == 0, "skipped_no_hooks", "done")
		if err != nil {
			outcome = "failed"
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.SetAttributes(attribute.String("outcome", outcome))
		span.End()
	}()
	if source.Repository != nil {
		span.SetAttributes(attribute.Int64("repo_id", source.Repository.ID))
	}
	owner := source.Owner

	var ws []*webhook_model.Webhook

	if source.Repository != nil {
		repoHooks, err := db.Find[webhook_model.Webhook](ctx, webhook_model.ListWebhookOptions{
			RepoID:   source.Repository.ID,
			IsActive: optional.Some(true),
		})
		if err != nil {
			return fmt.Errorf("ListWebhooksByOpts: %w", err)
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
			return fmt.Errorf("ListWebhooksByOpts: %w", err)
		}
		ws = append(ws, ownerHooks...)
	}

	// Add any admin-defined system webhooks
	systemHooks, err := webhook_model.GetSystemWebhooks(ctx, optional.Some(true))
	if err != nil {
		return fmt.Errorf("GetSystemWebhooks: %w", err)
	}
	ws = append(ws, systemHooks...)
	hooksFound = len(ws)

	if len(ws) == 0 {
		return nil
	}

	ref := getPayloadRef(p)
	pushCommits := -1
	if pushEvent, ok := p.(*api.PushPayload); ok {
		pushCommits = len(pushEvent.Commits)
	}
	for _, w := range ws {
		decision, err := prepareWebhook(ctx, w, event, p)
		mode, chosen := hookEventsMode(w), []string{}
		if mode == "choose_events" {
			chosen = w.EventsArray()
		}
		_, hookSpan := tracer.Start(ctx, "webhook_prepare.hook", trace.WithAttributes(
			attribute.Int64("hook_id", w.ID),
			attribute.String("hook_type", w.Type),
			attribute.String("hook_event", string(event)),
			attribute.String("hook_events_mode", mode),
			attribute.StringSlice("hook_chosen_events", chosen),
			attribute.String("hook_branch_filter", w.BranchFilter),
			attribute.String("payload_ref", ref.String()),
			attribute.String("payload_branch", ref.BranchName()),
			attribute.Int64("push_commits", int64(pushCommits)),
			attribute.String("hook_decision", decision),
		))
		hookSpan.End()
		if err != nil {
			return err
		}
		if decision == "task_created" {
			tasksCreated++
		}
	}
	return nil
}

// ReplayHookTask replays a webhook task
func ReplayHookTask(ctx context.Context, w *webhook_model.Webhook, uuid string) (err error) {
	ctx, span := tracer.Start(ctx, "webhook_replay", trace.WithAttributes(
		attribute.Int64("hook_id", w.ID),
		attribute.Int64("repo_id", w.RepoID),
		attribute.Int64("owner_id", w.OwnerID),
	))
	outcome := "failed"
	defer func() {
		span.SetAttributes(attribute.String("outcome", outcome))
		if err != nil && outcome == "failed" {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()
	task, err := webhook_model.ReplayHookTask(ctx, w.ID, uuid)
	if err != nil {
		if errors.Is(err, util.ErrNotExist) {
			outcome = "refused_not_found"
		}
		return err
	}
	span.SetAttributes(attribute.Int64("hook_task_id", task.ID), attribute.Bool("replay_task_delivered", task.IsDelivered))

	if err = enqueueHookTask(task.ID); err != nil {
		return err
	}
	outcome = "replayed"
	return nil
}
