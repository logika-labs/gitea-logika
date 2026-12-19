// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package org

import (
	"errors"

	issues_model "gitea.dev/models/issues"
	org_model "gitea.dev/models/organization"
	"gitea.dev/modules/util"
	"gitea.dev/routers/web/webop"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
)

// startOrgWrite opens web_org_write for an owner-only change made from the org's settings pages.
func startOrgWrite(ctx *context.Context, action string, attrs ...attribute.KeyValue) *webop.Op {
	attrs = append([]attribute.KeyValue{
		attribute.String("org_action", action),
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin),
		attribute.Bool("actor_is_org_owner", ctx.Org.IsOwner),
		attribute.Int64("org_id", ctx.Org.Organization.ID),
	}, attrs...)
	return webop.StartWebOp(ctx, "web_org_write", attrs...)
}

// logLabelOwner reads the label by id alone, apart from the org-scoped lookup the handler decides with.
func logLabelOwner(ctx *context.Context, op *webop.Op, labelID int64, key string) (orgID int64, found bool) {
	l, err := issues_model.GetLabelByID(ctx, labelID)
	switch {
	case issues_model.IsErrLabelNotExist(err) || errors.Is(err, util.ErrNotExist):
		if key != "label_org_id" {
			op.SetWebAttrs(attribute.Bool("label_exists_after", false))
		}
		return 0, false
	case err != nil:
		op.Error(err)
		return 0, false
	case key == "label_org_id":
		op.SetWebAttrs(attribute.Int64("label_org_id", l.OrgID))
	case key == "label_org_id_after":
		op.SetWebAttrs(attribute.Int64("label_org_id_after", l.OrgID))
	default:
		op.SetWebAttrs(attribute.Bool("label_exists_after", true))
	}
	return l.OrgID, true
}

// logTeamAfter reads the team and its units back after a create or edit.
func logTeamAfter(ctx *context.Context, op *webop.Op, teamID int64) {
	t, err := org_model.GetTeamByID(ctx, teamID)
	if err != nil {
		op.Error(err)
		return
	}
	if err := t.LoadUnits(ctx); err != nil {
		op.Error(err)
		return
	}
	maxUnitMode := 0
	for _, u := range t.Units {
		maxUnitMode = max(maxUnitMode, int(u.AccessMode))
	}
	op.SetWebAttrs(
		attribute.Int64("team_id", t.ID),
		attribute.Int64("team_org_id", t.OrgID),
		attribute.Int64("team_access_mode_after", int64(t.AccessMode)),
		attribute.Bool("team_includes_all_repos_after", t.IncludesAllRepositories),
		attribute.Bool("team_can_create_org_repo_after", t.CanCreateOrgRepo),
		attribute.Int64("team_unit_access_mode_max_after", int64(maxUnitMode)),
	)
}
