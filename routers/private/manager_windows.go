// Copyright 2020 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

//go:build windows

package private

import (
	"net/http"

	"gitea.dev/modules/graceful"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
)

// Restart is not implemented for Windows based servers as they can't fork
func Restart(ctx *context.PrivateContext) {
	op := startPrivateOp(ctx, "private_manager_command", attribute.String("manager_command", "restart"))
	defer op.end()
	op.refusePrivatef("refused_unsupported", http.StatusNotImplemented, "windows servers cannot be gracefully restarted - shutdown and restart manually")
}

// Shutdown causes the server to perform a graceful shutdown
func Shutdown(ctx *context.PrivateContext) {
	op := startPrivateOp(ctx, "private_manager_command", attribute.String("manager_command", "shutdown"))
	defer op.end()
	graceful.GetManager().DoGracefulShutdown()
	op.setPrivateOutcome("done")
	ctx.PlainText(http.StatusOK, "success")
}
