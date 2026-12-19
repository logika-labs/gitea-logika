// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package setting

import (
	audit_model "gitea.dev/models/audit"
	"gitea.dev/routers/web/repo/repotrace"
	shared_audit "gitea.dev/routers/web/shared/audit"
	"gitea.dev/services/context"
)

func ViewAuditLogs(ctx *context.Context) {
	span := repotrace.StartPageView(ctx, "settings_audit")
	defer span.End()

	shared_audit.View(ctx, shared_audit.ViewOptions{
		Template:  "repo/settings/audit_logs",
		ScopeType: audit_model.ScopeRepository,
		ScopeID:   ctx.Repo.Repository.ID,
		PageData:  map[string]any{"PageIsSettingsAudit": true},
	})
}
