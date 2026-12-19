// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package admin

import (
	"net/http"
	"runtime"

	"gitea.dev/modules/process"
	"gitea.dev/modules/setting"
	"gitea.dev/routers/web/webop"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
)

func monitorTraceCommon(ctx *context.Context) {
	ctx.Data["Title"] = ctx.Tr("admin.monitor")
	ctx.Data["PageIsAdminMonitorTrace"] = true
	// Hide the performance trace tab in production, because it shows a lot of SQLs and is not that useful for end users.
	// To avoid confusing end users, do not let them know this tab. End users should "download diagnosis report" instead.
	ctx.Data["ShowAdminPerformanceTraceTab"] = !setting.IsProd
}

// Stacktrace show admin monitor goroutines page
func Stacktrace(ctx *context.Context) {
	monitorTraceCommon(ctx)

	ctx.Data["GoroutineCount"] = runtime.NumGoroutine()

	show := ctx.FormString("show")
	ctx.Data["ShowGoroutineList"] = show
	// by default, do not do anything which might cause server errors, to avoid unnecessary 500 pages.
	// this page is the entrance of the chance to collect diagnosis report.
	if show != "" {
		showNoSystem := show == "process"
		processStacks, processCount, _, err := process.GetManager().ProcessStacktraces(false, showNoSystem)
		if err != nil {
			ctx.ServerError("GoroutineStacktrace", err)
			return
		}

		ctx.Data["ProcessStacks"] = processStacks
		ctx.Data["ProcessCount"] = processCount
	}

	ctx.HTML(http.StatusOK, tplStacktrace)
}

// StacktraceCancel cancels a process
func StacktraceCancel(ctx *context.Context) {
	pid := ctx.PathParam("pid")
	op := webop.StartWebOp(ctx, "web_admin_write",
		attribute.String("admin_action", "process_cancel"),
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin),
		attribute.String("process_id_requested", pid),
	)
	defer op.End()
	processType := ""
	processes, _ := process.GetManager().Processes(true, false)
	for _, p := range processes {
		if string(p.PID) == pid {
			processType = p.Type
			break
		}
	}
	op.SetWebAttrs(attribute.String("process_type_before", processType))
	process.GetManager().Cancel(process.IDType(pid))
	switch processType {
	case "":
		op.Outcome("skipped_not_found")
	case process.SystemProcessType:
		op.Outcome("skipped_system_process") // Cancel leaves system processes running
	default:
		op.Outcome("done")
	}
	ctx.JSONRedirect(setting.AppSubURL + "/-/admin/monitor/stacktrace")
}
