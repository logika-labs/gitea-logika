// Copyright 2025 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"net/http"

	issues_model "gitea.dev/models/issues"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/logika"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/web"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
)

// LockIssue lock an issue
func LockIssue(ctx *context.APIContext) {
	// swagger:operation PUT /repos/{owner}/{repo}/issues/{index}/lock issue issueLockIssue
	// ---
	// summary: Lock an issue
	// consumes:
	// - application/json
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repo
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repo
	//   type: string
	//   required: true
	// - name: index
	//   in: path
	//   description: index of the issue
	//   type: integer
	//   format: int64
	//   required: true
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/LockIssueOption"
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"

	reason := web.GetForm[*api.LockIssueOption](ctx).Reason
	span := utils.StartAction(ctx, "api_issue_lock_change", issueBase(ctx, attribute.String("api_lock_action", "lock"))...)
	defer utils.EndAction(ctx, span)
	issue := getRepoIssueByIndexForDoer(ctx, ctx.PathParamInt64("index"))
	if issue == nil {
		return
	}
	span.SetAttributes(issueFacts(ctx, issue)...)
	span.SetAttributes(lockFacts(ctx, issue)...)

	if !ctx.Repo.Permission.CanWriteIssuesOrPulls(issue.IsPull) {
		ctx.APIError(http.StatusForbidden, "no permission to lock this issue")
		return
	}

	if !issue.IsLocked {
		opt := &issues_model.IssueLockOptions{
			Doer:   lockDoer(ctx),
			Issue:  issue,
			Reason: reason,
		}

		issue.Repo = ctx.Repo.Repository
		err := issues_model.LockIssue(ctx, opt)
		if err != nil {
			ctx.APIErrorInternal(err)
			return
		}
	}
	span.SetAttributes(lockedAfter(ctx, issue)...)

	ctx.Status(http.StatusNoContent)
}

// UnlockIssue unlock an issue
func UnlockIssue(ctx *context.APIContext) {
	span := utils.StartAction(ctx, "api_issue_lock_change", issueBase(ctx, attribute.String("api_lock_action", "unlock"))...)
	defer utils.EndAction(ctx, span)
	// swagger:operation DELETE /repos/{owner}/{repo}/issues/{index}/lock issue issueUnlockIssue
	// ---
	// summary: Unlock an issue
	// consumes:
	// - application/json
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repo
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repo
	//   type: string
	//   required: true
	// - name: index
	//   in: path
	//   description: index of the issue
	//   type: integer
	//   format: int64
	//   required: true
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"

	issue := getRepoIssueByIndexForDoer(ctx, ctx.PathParamInt64("index"))
	if issue == nil {
		return
	}
	span.SetAttributes(issueFacts(ctx, issue)...)
	span.SetAttributes(lockFacts(ctx, issue)...)

	if !ctx.Repo.Permission.CanWriteIssuesOrPulls(issue.IsPull) {
		ctx.APIError(http.StatusForbidden, "no permission to unlock this issue")
		return
	}

	if issue.IsLocked {
		opt := &issues_model.IssueLockOptions{
			Doer:  lockDoer(ctx),
			Issue: issue,
		}

		issue.Repo = ctx.Repo.Repository
		err := issues_model.UnlockIssue(ctx, opt)
		if err != nil {
			ctx.APIErrorInternal(err)
			return
		}
	}
	span.SetAttributes(lockedAfter(ctx, issue)...)

	ctx.Status(http.StatusNoContent)
}

// lockDoer is who locks or unlocks: the signed-in user, or the repository's owner where the demo reinstates the
// bug that recorded the lock under it (LOGIKA_PLANT=lock_by_org).
func lockDoer(ctx *context.APIContext) *user_model.User {
	if logika.Planted("lock_by_org") {
		return ctx.ContextUser
	}
	return ctx.Doer
}

// lockFacts is the lock the issue is in and whom the lock will be recorded as done by.
func lockFacts(ctx *context.APIContext, issue *issues_model.Issue) []attribute.KeyValue {
	var actorID int64
	if actor := lockDoer(ctx); actor != nil {
		actorID = actor.ID
	}
	return []attribute.KeyValue{attribute.Bool("api_issue_locked_before", issue.IsLocked), attribute.Int64("api_lock_actor_id", actorID)}
}

func lockedAfter(ctx *context.APIContext, issue *issues_model.Issue) []attribute.KeyValue {
	reloaded, err := issues_model.GetIssueByID(ctx, issue.ID)
	if err != nil {
		return nil
	}
	return []attribute.KeyValue{attribute.Bool("api_issue_locked_after", reloaded.IsLocked)}
}
