// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package agit

import (
	"context"

	repo_model "gitea.dev/models/repo"
	"gitea.dev/modules/git"
	"gitea.dev/modules/logika"
	"gitea.dev/modules/private"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// ProcReceive turns the refs/for/* refs of a push into pull requests, one result per ref; a ref it refuses carries
// its reason in the result rather than an error.
func ProcReceive(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository, opts *ProcReceiveOptions) (results []private.HookProcReceiveRefResult, err error) {
	ctx, span := logika.Tracer.Start(ctx, "agit_proc_receive", trace.WithAttributes(
		attribute.Int64("repo_id", repo.ID),
		attribute.Int64("actor_user_id", opts.Doer.ID),
		attribute.Int("agit_refs_received", len(opts.OldCommitIDs)),
	))
	defer func() {
		refused, notMatched, withURL := 0, 0, 0
		for _, result := range results {
			switch {
			case result.Err != "":
				refused++
			case result.IsNotMatched:
				notMatched++
			case result.URL != "":
				withURL++
			}
		}
		outcome := "processed"
		if err != nil {
			outcome = "error"
			logika.Fail(span, err)
		} else {
			span.SetAttributes(
				attribute.Int("agit_results_returned", len(results)),
				attribute.Int("agit_refs_refused", refused),
				attribute.Int("agit_refs_not_matched", notMatched),
				attribute.Int("agit_refs_with_pull_request", withURL),
			)
		}
		span.SetAttributes(attribute.String("outcome", outcome))
		span.End()
	}()
	return procReceive(ctx, repo, gitRepo, opts)
}
