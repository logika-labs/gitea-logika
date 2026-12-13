// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"gitea.dev/models/db"
	"gitea.dev/modules/logika"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// listed records the figures of a list answer as the event api_repo_list: the page and limit asked for, the total the
// response reports and how many rows it carries.
func listed(ctx *context.APIContext, event string, list string, page db.ListOptions, total int64, returned int, attrs ...attribute.KeyValue) {
	var doerID int64
	if ctx.Doer != nil {
		doerID = ctx.Doer.ID
	}
	attrs = append(attrs,
		attribute.String("repo_list", list),
		attribute.String("outcome", "listed"),
		attribute.Int("repo_list_page", page.Page),
		attribute.Int("repo_list_limit", page.PageSize),
		attribute.Int64("repo_list_total", total),
		attribute.Int("repo_list_returned", returned),
		attribute.Int64("user_id", doerID))
	if ctx.Repo != nil && ctx.Repo.Repository != nil {
		attrs = append(attrs, attribute.Int64("repo_id", ctx.Repo.Repository.ID))
	}
	// logika: ignore[dynamic-span-name] -- every caller passes the literal "api_repo_list", which is what the map reads
	_, span := logika.Tracer.Start(ctx, event, trace.WithAttributes(attrs...))
	span.End()
}

// actor is who acted on which repository, the values every API write event carries.
func actor(ctx *context.APIContext) []attribute.KeyValue {
	attrs := []attribute.KeyValue{attribute.Bool("doer_is_site_admin", ctx.IsUserSiteAdmin())}
	if ctx.Doer != nil {
		attrs = append(attrs, attribute.Int64("user_id", ctx.Doer.ID))
	} else {
		attrs = append(attrs, attribute.Int64("user_id", 0))
	}
	if ctx.Repo != nil && ctx.Repo.Repository != nil {
		attrs = append(attrs, attribute.Int64("repo_id", ctx.Repo.Repository.ID), attribute.Bool("doer_is_repo_admin", ctx.IsUserRepoAdmin()))
	} else {
		attrs = append(attrs, attribute.Int64("repo_id", 0), attribute.Bool("doer_is_repo_admin", false))
	}
	return attrs
}
