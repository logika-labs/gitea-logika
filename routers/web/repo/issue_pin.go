// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"net/http"

	"gitea.dev/models/db"
	issues_model "gitea.dev/models/issues"
	"gitea.dev/modules/json"
	"gitea.dev/modules/log"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
)

// IssuePinOrUnpin pin or unpin a Issue
func IssuePinOrUnpin(ctx *context.Context) {
	span := startIssueUpdate(ctx, "pin_toggle")
	defer span.End()
	issue := GetActionIssue(ctx)
	if ctx.Written() {
		return
	}

	// If we don't do this, it will crash when trying to add the pin event to the comment history
	err := issue.LoadRepo(ctx)
	if err != nil {
		span.Fail(err)
		ctx.ServerError("LoadRepo", err)
		return
	}

	// PinOrUnpin pins or unpins a Issue
	_, err = issues_model.GetIssuePin(ctx, issue)
	if err != nil && !db.IsErrNotExist(err) {
		span.Fail(err)
		ctx.ServerError("GetIssuePin", err)
		return
	}
	span.Span.SetAttributes(attribute.Bool("issue_was_pinned", err == nil))

	if db.IsErrNotExist(err) {
		err = issues_model.PinIssue(ctx, issue, ctx.Doer)
	} else {
		err = issues_model.UnpinIssue(ctx, issue, ctx.Doer)
	}

	if err != nil {
		if issues_model.IsErrIssueMaxPinReached(err) {
			span.Refuse("max_pinned")
			ctx.JSONError(ctx.Tr("repo.issues.max_pinned"))
		} else {
			span.Fail(err)
			ctx.ServerError("Pin/Unpin failed", err)
		}
		return
	}

	ctx.JSONRedirect(issue.Link())
}

// IssueUnpin unpins a Issue
func IssueUnpin(ctx *context.Context) {
	span := startIssueUpdate(ctx, "unpin")
	defer span.End()
	issue, err := issues_model.GetIssueByIndex(ctx, ctx.Repo.Repository.ID, ctx.PathParamInt64("index"))
	if err != nil {
		if !issues_model.IsErrIssueNotExist(err) {
			span.Fail(err)
		}
		ctx.ServerError("GetIssueByIndex", err)
		return
	}
	setIssueSpanAttrs(ctx, issue)

	// If we don't do this, it will crash when trying to add the pin event to the comment history
	err = issue.LoadRepo(ctx)
	if err != nil {
		span.Fail(err)
		ctx.ServerError("LoadRepo", err)
		return
	}

	err = issues_model.UnpinIssue(ctx, issue, ctx.Doer)
	if err != nil {
		span.Fail(err)
		ctx.ServerError("UnpinIssue", err)
		return
	}

	ctx.Status(http.StatusNoContent)
}

// IssuePinMove moves a pinned Issue
func IssuePinMove(ctx *context.Context) {
	span := startIssueUpdate(ctx, "pin_move")
	defer span.End()
	if ctx.Doer == nil {
		span.Refuse("unauthenticated")
		ctx.JSON(http.StatusForbidden, "Only signed in users are allowed to perform this action.")
		return
	}

	type movePinIssueForm struct {
		ID       int64 `json:"id"`
		Position int   `json:"position"`
	}

	form := &movePinIssueForm{}
	if err := json.NewDecoder(ctx.Req.Body).Decode(&form); err != nil {
		span.Refuse("invalid_body")
		ctx.ServerError("Decode", err)
		return
	}

	issue, err := issues_model.GetIssueByID(ctx, form.ID)
	if err != nil {
		if !issues_model.IsErrIssueNotExist(err) {
			span.Fail(err)
		}
		ctx.ServerError("GetIssueByID", err)
		return
	}
	setIssueSpanAttrs(ctx, issue)

	if issue.RepoID != ctx.Repo.Repository.ID {
		span.Refuse("issue_of_other_repo")
		ctx.Status(http.StatusNotFound)
		log.Error("Issue does not belong to this repository")
		return
	}

	err = issues_model.MovePin(ctx, issue, form.Position)
	if err != nil {
		span.Fail(err)
		ctx.ServerError("MovePin", err)
		return
	}

	ctx.Status(http.StatusNoContent)
}
