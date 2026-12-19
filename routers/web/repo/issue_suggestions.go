// Copyright 2024 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"net/http"

	"gitea.dev/models/unit"
	"gitea.dev/routers/web/repo/repotrace"
	"gitea.dev/services/context"
	issue_service "gitea.dev/services/issue"
)

// IssueSuggestions returns a list of issue suggestions
func IssueSuggestions(ctx *context.Context) {
	span := repotrace.StartPageView(ctx, "issue_suggestions", unit.TypeIssues, unit.TypePullRequests)
	defer span.End()

	keyword := ctx.Req.FormValue("q")

	isPull, ok := issueTypeFilter(ctx, "")
	if !ok {
		ctx.HTTPError(http.StatusForbidden, "no permission to read issues or pulls")
		return
	}

	suggestions, err := issue_service.GetSuggestion(ctx, ctx.Repo.Repository, isPull, keyword)
	if err != nil {
		ctx.ServerError("GetSuggestion", err)
		return
	}

	ctx.JSON(http.StatusOK, suggestions)
}
