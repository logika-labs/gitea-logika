// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package admin

import (
	"fmt"
	"net/http"
	"time"

	audit_model "gitea.dev/models/audit"
	"gitea.dev/modules/httplib"
	"gitea.dev/modules/log"
	shared_audit "gitea.dev/routers/web/shared/audit"
	"gitea.dev/routers/web/webop"
	"gitea.dev/services/audit"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
)

const auditExportPageSize = 1000

func ViewAuditLogs(ctx *context.Context) {
	shared_audit.View(ctx, shared_audit.ViewOptions{
		Template: "admin/audit/list",
		PageData: map[string]any{"PageIsAdminMonitorAudit": true},
	})
}

func ExportAuditLogs(ctx *context.Context) {
	op := webop.StartWebOp(ctx, "web_admin_audit_export",
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin),
		attribute.Int64("audit_export_page_size", auditExportPageSize),
	)
	defer op.End()
	written, pages := 0, 0
	defer func() {
		op.SetWebAttrs(attribute.Int64("audit_events_written", int64(written)), attribute.Int64("audit_export_pages", int64(pages)))
	}()
	// the export mirrors the filters of the listing it was started from
	searchOpts := shared_audit.SearchOptionsFromRequest(ctx, "", 0)
	searchOpts.Sort = audit_model.SortTimestampAsc
	searchOpts.PageSize = auditExportPageSize

	page := 1
	findPage := func() ([]*audit_model.Event, int64, error) {
		searchOpts.Page = page
		return audit.FindEvents(ctx, searchOpts)
	}

	// the first page is fetched before any header is written so a failing query still results in a proper error page
	events, total, err := findPage()
	if err != nil {
		op.Fail(err)
		ctx.ServerError("FindEvents", err)
		return
	}
	op.SetWebAttrs(attribute.Int64("audit_events_total", total))

	httplib.ServeSetHeaders(ctx.Resp, httplib.ServeHeaderOptions{
		ContentType:        "application/x-ndjson; charset=utf-8",
		Filename:           fmt.Sprintf("gitea-audit-log-%s.jsonl", time.Now().UTC().Format("20060102-150405Z")),
		ContentDisposition: httplib.ContentDispositionAttachment,
	})
	ctx.SetTotalCountHeader(total) // lets a client detect an export truncated by a mid-stream failure
	ctx.Resp.WriteHeader(http.StatusOK)

	for {
		if err := audit.WriteEventsAsJSON(ctx.Resp, events); err != nil {
			op.Outcome("stopped_client_gone") // the client went away mid-download
			log.Debug("Unable to write audit log export: %v", err)
			return
		}
		written += len(events)
		pages++
		if len(events) < auditExportPageSize {
			op.Outcome("exported")
			return
		}

		page++
		events, _, err = findPage()
		if err != nil {
			op.Fail(err)
			log.Error("Unable to continue audit log export: %v", err)
			return
		}
	}
}
