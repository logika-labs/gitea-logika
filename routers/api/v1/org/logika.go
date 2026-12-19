// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package org

import (
	"errors"
	"slices"
	"strings"

	actions_model "gitea.dev/models/actions"
	"gitea.dev/models/db"
	"gitea.dev/models/organization"
	secret_model "gitea.dev/models/secret"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/util"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
)

var tracer = otel.Tracer("gitea.dev/routers/api/v1/org")

// countOrgScoped counts, apart from the code under judgement, the organization-level rows of that name
// (secret and variable names are stored upper-case).
func countOrgScoped(ctx *context.APIContext, bean any, name string) (int64, error) {
	return db.GetEngine(ctx).Where("owner_id = ? AND repo_id = 0 AND name = ?", ctx.Org.Organization.ID, strings.ToUpper(name)).Count(bean)
}

func countOrgSecrets(ctx *context.APIContext, name string) (int64, error) {
	return countOrgScoped(ctx, new(secret_model.Secret), name)
}

func countOrgVariables(ctx *context.APIContext, name string) (int64, error) {
	return countOrgScoped(ctx, new(actions_model.ActionVariable), name)
}

// logBlockState logs whether the organization blocks the user the path names; suffix says which side of the change.
func logBlockState(ctx *context.APIContext, span *utils.APISpan, suffix string) {
	blockee, err := user_model.GetUserByName(ctx, ctx.PathParam("username"))
	if err != nil {
		if !user_model.IsErrUserNotExist(err) {
			span.Fail(err)
		}
		return
	}
	_, err = user_model.GetBlocking(ctx, ctx.Org.Organization.ID, blockee.ID)
	if err != nil && !errors.Is(err, util.ErrNotExist) {
		span.Fail(err)
		return
	}
	span.LogAPIAttrs(attribute.Int64("blocker_id", ctx.Org.Organization.ID), attribute.Int64("blockee_id", blockee.ID),
		attribute.Bool("blockee_is_org", blockee.IsOrganization()), attribute.Bool("block_exists"+suffix, err == nil))
}

// logAvatarState logs the organization's avatar as stored; suffix says which side of the change.
func logAvatarState(ctx *context.APIContext, span *utils.APISpan, suffix string) {
	stored, err := user_model.GetUserByID(ctx, ctx.Org.Organization.ID)
	if err != nil {
		span.Fail(err)
		return
	}
	hashKey := "avatar_hash_set" + suffix
	if suffix == "_after" {
		hashKey = "avatar_hash_set"
	}
	span.LogAPIAttrs(attribute.Bool(hashKey, stored.Avatar != ""), attribute.Bool("use_custom_avatar"+suffix, stored.UseCustomAvatar))
}

// logTeamsListed logs a team list beside the teams in it of another organization, and the private teams
// listed to an actor who is neither a site admin, an owner nor a member of them.
func logTeamsListed(ctx *context.APIContext, operation string, opts *organization.SearchTeamOptions, teams organization.TeamList, total int64) {
	orgID := opts.OrgID
	foreign, hidden := 0, 0
	var memberOf []int64
	privileged := ctx.Doer != nil && ctx.Doer.IsAdmin
	if orgID != 0 && ctx.Doer != nil && !privileged {
		isOwner, err := organization.IsOrganizationOwner(ctx, orgID, ctx.Doer.ID)
		if err != nil {
			utils.CurrentAPISpan(ctx).Fail(err)
			return
		}
		privileged = isOwner
		if !privileged {
			if memberOf, err = organization.OrgFromUser(ctx.Org.Organization.AsUser()).GetUserTeamIDs(ctx, ctx.Doer.ID); err != nil {
				utils.CurrentAPISpan(ctx).Fail(err)
				return
			}
		}
	}
	for _, t := range teams {
		if orgID != 0 && t.OrgID != orgID {
			foreign++
		}
		if orgID != 0 && !privileged && t.IsPrivate() && !slices.Contains(memberOf, t.ID) {
			hidden++
		}
	}
	utils.LogListed(ctx, operation, opts.ListOptions, len(teams), total,
		attribute.Int64("listed_foreign", int64(foreign)), attribute.Int64("listed_outside_filter", int64(hidden)),
		attribute.Int64("list_keyword_length", int64(len(opts.Keyword))))
}

// logMembersListed logs a member list beside, counted apart, the listed users who are not members of the
// organization and, on a public-only list, those whose membership is private.
func logMembersListed(ctx *context.APIContext, operation string, listOptions db.ListOptions, members []*user_model.User, total int64) {
	publicOnly := operation == "org.ListPublicMembers"
	if !publicOnly && ctx.Doer != nil && !ctx.Doer.IsAdmin {
		isMember, err := ctx.Org.Organization.IsOrgMember(ctx, ctx.Doer.ID)
		if err != nil {
			utils.CurrentAPISpan(ctx).Fail(err)
			return
		}
		publicOnly = !isMember
	} else if !publicOnly && ctx.Doer == nil {
		publicOnly = true
	}
	ids := make([]int64, len(members))
	for i, m := range members {
		ids[i] = m.ID
	}
	var memberRows, privateRows int64
	if len(ids) > 0 {
		var err error
		if memberRows, err = db.GetEngine(ctx).Where("org_id = ?", ctx.Org.Organization.ID).In("uid", ids).Count(new(organization.OrgUser)); err != nil {
			utils.CurrentAPISpan(ctx).Fail(err)
			return
		}
		if privateRows, err = db.GetEngine(ctx).Where("org_id = ? AND is_public = ?", ctx.Org.Organization.ID, false).In("uid", ids).Count(new(organization.OrgUser)); err != nil {
			utils.CurrentAPISpan(ctx).Fail(err)
			return
		}
	}
	outside := int64(0)
	if publicOnly {
		outside = privateRows
	}
	utils.LogListed(ctx, operation, listOptions, len(members), total,
		attribute.Bool("list_public_only", publicOnly), attribute.Int64("listed_foreign", int64(len(ids))-memberRows),
		attribute.Int64("listed_outside_filter", outside))
}
