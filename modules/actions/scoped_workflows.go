// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package actions

import (
	"context"

	"gitea.dev/modules/actions/jobparser"
	"gitea.dev/modules/git"
	"gitea.dev/modules/log"
	"gitea.dev/modules/setting"
	api "gitea.dev/modules/structs"
	webhook_module "gitea.dev/modules/webhook"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// ListScopedWorkflows lists scoped workflow files (under SCOPED_WORKFLOW_DIRS) at the given commit.
func ListScopedWorkflows(ctx context.Context, gitRepo *git.Repository, commit *git.Commit) (string, git.Entries, error) {
	return listWorkflowsInDirs(ctx, gitRepo, commit, setting.Actions.ScopedWorkflowDirs)
}

// ParsedScopedWorkflow is one scoped workflow's source-side parse result
type ParsedScopedWorkflow struct {
	EntryName   string
	DisplayName string             // the workflow `name:` or base file name
	Content     []byte             // raw content of the workflow file
	Events      []*jobparser.Event // decoded `on:` events
}

// ParseScopedWorkflows lists and parses the scoped workflow files at sourceCommit (under SCOPED_WORKFLOW_DIRS).
func ParseScopedWorkflows(ctx context.Context, gitRepo *git.Repository, sourceCommit *git.Commit) ([]*ParsedScopedWorkflow, error) {
	_, entries, err := ListScopedWorkflows(ctx, gitRepo, sourceCommit)
	if err != nil {
		return nil, err
	}

	parsed := make([]*ParsedScopedWorkflow, 0, len(entries))
	for _, entry := range entries {
		content, err := GetContentFromEntry(ctx, gitRepo, entry)
		if err != nil {
			return nil, err
		}

		// one workflow may have multiple events
		events, err := GetEventsFromContent(content)
		if err != nil {
			log.Warn("ignore invalid scoped workflow %q: %v", entry.Name(), err)
			continue
		}
		parsed = append(parsed, &ParsedScopedWorkflow{
			EntryName:   entry.Name(),
			DisplayName: WorkflowDisplayName(entry.Name(), content),
			Content:     content,
			Events:      events,
		})
	}
	return parsed, nil
}

// MatchScopedWorkflows evaluates already-parsed scoped workflows against one consuming event.
// It returns the workflows whose `on:` matches, and those that matched the event but were excluded by a branch/paths filter (filtered).
func MatchScopedWorkflows(
	ctx context.Context,
	parsed []*ParsedScopedWorkflow,
	sourceCommitSHA string,
	consumerGitRepo *git.Repository,
	consumerCommit *git.Commit,
	inputEvent webhook_module.HookEventType,
	payload api.Payloader,
) (matched, filtered []*DetectedWorkflow) {
	eventsConsidered := 0
	_, span := tracer.Start(ctx, "actions_scoped_workflows_match", trace.WithAttributes(
		attribute.String("actions_trigger_event", string(inputEvent)),
		attribute.Int64("actions_workflow_files", int64(len(parsed))),
	))
	defer func() {
		span.SetAttributes(
			attribute.Int64("actions_workflow_events", int64(eventsConsidered)),
			attribute.Int64("actions_workflows_matched", int64(len(matched))),
			attribute.Int64("actions_workflows_filtered", int64(len(filtered))),
			attribute.StringSlice("actions_workflows_matched_names", detectedNames(matched)),
		)
		span.End()
	}()
	for _, p := range parsed {
		eventsConsidered += len(p.Events)
		for _, evt := range p.Events {
			if evt.IsSchedule() {
				// schedule is a non-target for scoped workflows
				continue
			}
			dwf := &DetectedWorkflow{
				EntryName:       p.EntryName,
				TriggerEvent:    evt,
				Content:         p.Content,
				SourceCommitSHA: sourceCommitSHA,
			}
			switch detectWorkflowMatch(ctx, consumerGitRepo, consumerCommit, inputEvent, payload, evt) {
			case detectMatched:
				matched = append(matched, dwf)
			case detectFilteredOut:
				filtered = append(filtered, dwf)
			case detectNotApplicable:
			}
		}
	}
	return matched, filtered
}
