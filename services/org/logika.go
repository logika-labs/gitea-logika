// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package org

import (
	"context"
	"strings"

	"gitea.dev/models/db"
	"gitea.dev/models/organization"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/services/org")

// endOutcomeSpan closes a span with its outcome: a refusal of the caller's request is no error of ours.
func endOutcomeSpan(span trace.Span, outcome string, err error) {
	span.SetAttributes(attribute.String("outcome", outcome))
	if err != nil && !strings.HasPrefix(outcome, "refused_") {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.End()
}

// membershipAttrs reads a user's membership and the team's counter apart from the change, before or after it.
func membershipAttrs(ctx context.Context, team *organization.Team, userID int64, when string) []attribute.KeyValue {
	inTeam, _ := db.GetEngine(ctx).Where("team_id = ? AND uid = ?", team.ID, userID).Exist(new(organization.TeamUser))
	inOrg, _ := db.GetEngine(ctx).Where("org_id = ? AND uid = ?", team.OrgID, userID).Exist(new(organization.OrgUser))
	rows, _ := db.GetEngine(ctx).Where("team_id = ?", team.ID).Count(new(organization.TeamUser))
	stored := &organization.Team{}
	has, _ := db.GetEngine(ctx).ID(team.ID).Cols("num_members").Get(stored)
	if when == "after" {
		attrs := []attribute.KeyValue{
			attribute.Int64("team_members_counted_after", rows),
			attribute.Bool("team_member_after", inTeam),
			attribute.Bool("org_member_after", inOrg),
		}
		if has {
			attrs = append(attrs, attribute.Int64("team_num_members_after", int64(stored.NumMembers)))
		}
		if owners, err := ownerTeamMembers(ctx, team.OrgID); err == nil {
			attrs = append(attrs, attribute.Int64("owner_team_members_after", owners))
		}
		return attrs
	}
	attrs := []attribute.KeyValue{
		attribute.Int64("team_members_counted_before", rows),
		attribute.Bool("team_member_before", inTeam),
	}
	if has {
		attrs = append(attrs, attribute.Int64("team_num_members_before", int64(stored.NumMembers)))
	}
	if owners, err := ownerTeamMembers(ctx, team.OrgID); err == nil {
		attrs = append(attrs, attribute.Int64("owner_team_members_before", owners))
	}
	return attrs
}

func ownerTeamMembers(ctx context.Context, orgID int64) (int64, error) {
	return db.GetEngine(ctx).Table("team_user").Join("INNER", "team", "team.id = team_user.team_id").
		Where("team.org_id = ? AND team.lower_name = ?", orgID, strings.ToLower(organization.OwnerTeamName)).Count()
}
