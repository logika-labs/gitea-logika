// Copyright 2020 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package private

import (
	"net/http"
	"time"

	"gitea.dev/models/db"
	"gitea.dev/modules/graceful"
	"gitea.dev/modules/graceful/releasereopen"
	"gitea.dev/modules/log"
	"gitea.dev/modules/private"
	"gitea.dev/modules/queue"
	"gitea.dev/modules/templates"
	"gitea.dev/modules/web"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
)

// ReloadTemplates reloads all the templates
func ReloadTemplates(ctx *context.PrivateContext) {
	op := startPrivateOp(ctx, "private_manager_command", attribute.String("manager_command", "reload_templates"))
	defer op.end()
	err := templates.ReloadAllTemplates()
	if err != nil {
		op.failPrivatef("Template error: %v", err)
		return
	}
	op.setPrivateOutcome("done")
	ctx.PlainText(http.StatusOK, "success")
}

// FlushQueues flushes all the Queues
func FlushQueues(ctx *context.PrivateContext) {
	opts := web.GetForm[*private.FlushOptions](ctx)
	op := startPrivateOp(ctx, "private_manager_command", attribute.String("manager_command", "flush_queues"), attribute.Bool("flush_non_blocking", opts.NonBlocking))
	defer op.end()
	if opts.NonBlocking {
		// Save the hammer ctx here - as a new one is created each time you call this.
		baseCtx := graceful.GetManager().HammerContext()
		go func() {
			err := queue.GetManager().FlushAll(baseCtx, time.Duration(opts.Timeout))
			if err != nil {
				log.Error("Flushing request timed-out with error: %v", err)
			}
		}()
		op.setPrivateOutcome("started")
		ctx.JSON(http.StatusAccepted, private.Response{
			UserMsg: "Flushing",
		})
		return
	}
	err := queue.GetManager().FlushAll(ctx, time.Duration(opts.Timeout))
	if err != nil {
		op.recordPrivateError(err)
		op.refusePrivatef("timed_out", http.StatusRequestTimeout, "%v", err)
		return
	}
	op.setPrivateOutcome("done")
	ctx.PlainText(http.StatusOK, "success")
}

// PauseLogging pauses logging
func PauseLogging(ctx *context.PrivateContext) {
	op := startPrivateOp(ctx, "private_manager_command", attribute.String("manager_command", "pause_logging"))
	defer op.end()
	log.GetManager().PauseAll()
	op.setPrivateOutcome("done")
	ctx.PlainText(http.StatusOK, "success")
}

// ResumeLogging resumes logging
func ResumeLogging(ctx *context.PrivateContext) {
	op := startPrivateOp(ctx, "private_manager_command", attribute.String("manager_command", "resume_logging"))
	defer op.end()
	log.GetManager().ResumeAll()
	op.setPrivateOutcome("done")
	ctx.PlainText(http.StatusOK, "success")
}

// ReleaseReopenLogging releases and reopens logging files
func ReleaseReopenLogging(ctx *context.PrivateContext) {
	op := startPrivateOp(ctx, "private_manager_command", attribute.String("manager_command", "release_reopen_logging"))
	defer op.end()
	if err := releasereopen.GetManager().ReleaseReopen(); err != nil {
		op.failPrivatef("Error during release and reopen: %v", err)
		return
	}
	op.setPrivateOutcome("done")
	ctx.PlainText(http.StatusOK, "success")
}

// SetLogSQL re-sets database SQL logging
func SetLogSQL(ctx *context.PrivateContext) {
	op := startPrivateOp(ctx, "private_manager_command", attribute.String("manager_command", "set_log_sql"))
	defer op.end()
	db.SetLogSQL(ctx, ctx.FormBool("on"))
	op.setPrivateOutcome("done")
	ctx.PlainText(http.StatusOK, "success")
}
