// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"strconv"
	"strings"

	"gitea.dev/models/db"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/modules/setting"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
)

// logRepoGitGate logs the repository state the branch and file writes refuse on.
func logRepoGitGate(span *utils.APISpan, repo *repo_model.Repository) {
	span.LogAPIAttrs(attribute.Bool("repo_is_empty", repo.IsEmpty), attribute.Bool("repo_is_mirror", repo.IsMirror))
}

// logListPage logs the page a list handler was asked for beside the one it applied.
func logListPage(ctx *context.APIContext, span *utils.APISpan, opts db.ListOptions) {
	span.LogAPIAttrs(attribute.Int64("list_page_size_requested", int64(ctx.FormInt("limit"))),
		attribute.Int64("list_page", int64(opts.Page)), attribute.Int64("list_page_size", int64(opts.PageSize)),
		attribute.Int64("list_max_page_size", int64(setting.API.MaxResponseItems)))
}

// logListResult logs what a list handler answered: the items on the page, the total it reported, and how many items belong elsewhere.
func logListResult(span *utils.APISpan, returned int, total int64, otherScope int) {
	span.LogAPIAttrs(attribute.Int64("list_items_returned", int64(returned)), attribute.Int64("list_total", total),
		attribute.Int64("list_items_other_scope", int64(otherScope)))
}

func joinIDs(ids []int64) string {
	s := make([]string, len(ids))
	for i, id := range ids {
		s[i] = strconv.FormatInt(id, 10)
	}
	return strings.Join(s, ",")
}
