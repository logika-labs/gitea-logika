// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package setting

import (
	"gitea.dev/models/db"
	deploykey_model "gitea.dev/models/deploykey"
	git_model "gitea.dev/models/git"
	repo_model "gitea.dev/models/repo"
	unit_model "gitea.dev/models/unit"
	"gitea.dev/models/webhook"
	"gitea.dev/modules/setting"
	"gitea.dev/routers/web/repo/repotrace"
	"gitea.dev/services/context"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// collaboratorMode reads the user's stored collaboration mode on the repository, 0 when none
func collaboratorMode(ctx *context.Context, userID int64) int64 {
	if ctx.Repo.Repository == nil {
		return 0
	}
	c, err := repo_model.GetCollaboration(ctx, ctx.Repo.Repository.ID, userID)
	if err != nil || c == nil {
		return 0
	}
	return int64(c.Mode)
}

// startCollaboratorWrite opens the repo_collaborator_write span of a handler changing who may access the repository
func startCollaboratorWrite(ctx *context.Context, action string) *repotrace.Handler {
	attrs := []attribute.KeyValue{
		attribute.String("collab_action", action),
		attribute.Int64("repo_access_mode", repotrace.RepoMode(ctx)),
	}
	if ctx.Repo.Owner != nil {
		attrs = append(attrs, attribute.Bool("owner_is_org", ctx.Repo.Owner.IsOrganization()))
		if ctx.Repo.Owner.IsOrganization() {
			attrs = append(attrs, attribute.Bool("org_repo_admin_change_team_access", ctx.Repo.Owner.RepoAdminChangeTeamAccess))
		}
	}
	return repotrace.StartRepoHandler(ctx, "repo_collaborator_write", attrs...)
}

// startDeployKeyWrite opens the repo_deploy_key_write span of a handler adding, removing or renewing a deploy key or token
func startDeployKeyWrite(ctx *context.Context, action string) *repotrace.Handler {
	return repotrace.StartRepoHandler(ctx, "repo_deploy_key_write",
		attribute.String("deploy_key_action", action),
		attribute.Int64("repo_access_mode", repotrace.RepoMode(ctx)),
		attribute.Bool("repo_is_archived", ctx.Repo.Repository.IsArchived),
	)
}

// logDeployKeyStored logs the deploy key as the write stored it
func logDeployKeyStored(ctx *context.Context, span *repotrace.Handler, key *deploykey_model.DeployKey) {
	stored, err := deploykey_model.GetDeployKeyByID(ctx, key.RepoID, key.ID)
	if err != nil {
		span.Fail(err)
		return
	}
	span.Span.SetAttributes(
		attribute.Int64("deploy_key_id", stored.ID),
		attribute.Int64("deploy_key_repo_id_after", stored.RepoID),
		attribute.Int64("deploy_key_mode_after", int64(stored.Mode)),
		attribute.Bool("deploy_key_is_token", stored.KeyType == deploykey_model.KeyTypeToken),
	)
}

func deployKeyExists(ctx *context.Context, id int64) bool {
	has, _ := db.GetEngine(ctx).ID(id).Exist(new(deploykey_model.DeployKey))
	return has
}

// startProtectionWrite opens the repo_protection_write span of a handler changing branch or tag protection rules
func startProtectionWrite(ctx *context.Context, action string) *repotrace.Handler {
	return repotrace.StartRepoHandler(ctx, "repo_protection_write",
		attribute.String("protection_action", action),
		attribute.Int64("repo_access_mode", repotrace.RepoMode(ctx)),
	)
}

// logBranchRuleStored logs the branch protection rule as stored after the save, read back by its name
func logBranchRuleStored(ctx *context.Context, span *repotrace.Handler, ruleName string) {
	stored, err := git_model.GetProtectedBranchRuleByName(ctx, ctx.Repo.Repository.ID, ruleName)
	if err != nil || stored == nil {
		span.Fail(err)
		return
	}
	span.Span.SetAttributes(
		attribute.String("protection_rule_after", stored.RuleName),
		attribute.Int64("protection_repo_id_after", stored.RepoID),
		attribute.Bool("rule_can_push_after", stored.CanPush),
		attribute.Bool("rule_can_force_push_after", stored.CanForcePush),
		attribute.Bool("rule_status_check_enabled_after", stored.EnableStatusCheck),
		attribute.Int64("rule_required_approvals_after", stored.RequiredApprovals),
		attribute.Bool("rule_block_admin_merge_override_after", stored.BlockAdminMergeOverride),
	)
}

// logTagRuleStored logs the protected tag rule as stored after the write, read back by its id
func logTagRuleStored(ctx *context.Context, span *repotrace.Handler, id int64) {
	stored, err := git_model.GetProtectedTagByID(ctx, id)
	span.Fail(err)
	span.Span.SetAttributes(attribute.Bool("protected_tag_exists_after", stored != nil))
	if stored != nil {
		span.Span.SetAttributes(
			attribute.String("protected_tag_pattern_after", stored.NamePattern),
			attribute.Int64("protected_tag_repo_id_after", stored.RepoID),
		)
	}
}

// startWebhookWrite opens the repo_webhook_write span of a handler changing or firing a webhook, on a repository, owner or site admin page
func startWebhookWrite(ctx *context.Context, action string) *repotrace.Handler {
	scope, scopeRepoID, scopeOwnerID := "unknown", int64(0), int64(0)
	switch {
	case ctx.Data["PageIsRepoSettings"] == true && ctx.Repo.Repository != nil:
		scope, scopeRepoID = "repo", ctx.Repo.Repository.ID
	case ctx.Data["PageIsOrgSettings"] == true && ctx.ContextUser != nil:
		scope, scopeOwnerID = "owner", ctx.ContextUser.ID
	case ctx.Data["PageIsUserSettings"] == true && ctx.Doer != nil:
		scope, scopeOwnerID = "owner", ctx.Doer.ID
	case ctx.Data["PageIsAdmin"] == true:
		scope = "admin"
	}
	attrs := []attribute.KeyValue{
		attribute.String("webhook_action", action),
		attribute.String("webhook_scope", scope),
		attribute.Int64("scope_repo_id", scopeRepoID),
		attribute.Int64("scope_owner_id", scopeOwnerID),
	}
	if scopeRepoID != 0 {
		attrs = append(attrs, attribute.Int64("repo_access_mode", repotrace.RepoMode(ctx)))
	}
	return repotrace.StartRepoHandler(ctx, "repo_webhook_write", attrs...)
}

// logHookFound logs the webhook the handler found and acts on, as stored
func logHookFound(ctx *context.Context, w *webhook.Webhook) {
	trace.SpanFromContext(ctx).SetAttributes(
		attribute.Int64("hook_id", w.ID),
		attribute.String("hook_type", w.Type),
		attribute.Int64("hook_repo_id", w.RepoID),
		attribute.Int64("hook_owner_id", w.OwnerID),
		attribute.Bool("hook_is_system", w.IsSystemWebhook),
	)
}

// logHookStored logs the webhook as stored after the write, read back by its id
func logHookStored(ctx *context.Context, span *repotrace.Handler, id int64) {
	stored, err := webhook.GetWebhookByID(ctx, id)
	if err != nil {
		span.Fail(err)
		return
	}
	span.Span.SetAttributes(
		attribute.Int64("hook_id", stored.ID),
		attribute.Int64("hook_repo_id_after", stored.RepoID),
		attribute.Int64("hook_owner_id_after", stored.OwnerID),
		attribute.Bool("hook_is_active_after", stored.IsActive),
		attribute.Bool("hook_is_system_after", stored.IsSystemWebhook),
	)
}

// startOptionsWrite opens the repo_options_write span of the repository options form, one action per post
func startOptionsWrite(ctx *context.Context, action string) *repotrace.Handler {
	repo := ctx.Repo.Repository
	return repotrace.StartRepoHandler(ctx, "repo_options_write",
		attribute.String("options_action", action),
		attribute.Int64("repo_access_mode", repotrace.RepoMode(ctx)),
		attribute.Bool("repo_archived_before", repo.IsArchived),
		attribute.Bool("repo_is_mirror", repo.IsMirror),
		attribute.Bool("repo_is_fork", repo.IsFork),
		attribute.Int64("repo_status_before", int64(repo.Status)),
		attribute.Bool("mirrors_enabled", setting.Mirror.Enabled),
	)
}

// confirmRepoName logs the repository name typed to confirm a dangerous action beside the real one, and tells whether they match
func confirmRepoName(ctx *context.Context, repo *repo_model.Repository, typed string) bool {
	span := repotrace.CurrentRepoHandler(ctx)
	span.Span.SetAttributes(attribute.String("repo_full_name", repo.FullName()), attribute.String("repo_name_confirmed", typed))
	if repo.FullName() != typed {
		span.Refuse("confirm_name_mismatch")
		return false
	}
	return true
}

// logMirrorInterval logs a mirror interval as typed and as parsed (-1 when unparsable) beside the configured minimum
func logMirrorInterval(span *repotrace.Handler, typed string, parsed time.Duration, err error) {
	seconds := int64(parsed.Seconds())
	if err != nil {
		seconds = -1
	}
	span.Span.SetAttributes(
		attribute.String("mirror_interval_requested", typed),
		attribute.Int64("mirror_interval_parsed_seconds", seconds),
		attribute.Int64("mirror_min_interval_seconds", int64(setting.Mirror.MinInterval.Seconds())),
	)
}

// findPushMirror looks the push mirror up within the repository, logging the id asked for and the repository it belongs to
func findPushMirror(ctx *context.Context, id int64) *repo_model.PushMirror {
	span := repotrace.CurrentRepoHandler(ctx)
	span.Span.SetAttributes(attribute.Int64("push_mirror_id", id))
	m, _, err := repo_model.GetPushMirrorByIDAndRepoID(ctx, id, ctx.Repo.Repository.ID)
	if m == nil {
		span.Fail(err)
		span.Refuse("push_mirror_not_found")
		return nil
	}
	span.Span.SetAttributes(attribute.Int64("push_mirror_repo_id", m.RepoID))
	return m
}

// logUnitsStored counts, after the write, requested units missing and disabled units left
func logUnitsStored(ctx *context.Context, span *repotrace.Handler, units []repo_model.RepoUnit, deleted []unit_model.Type) {
	stored, err := repo_model.GetRepositoryByID(ctx, ctx.Repo.Repository.ID)
	if err == nil {
		err = stored.LoadUnits(ctx)
	}
	if err != nil {
		span.Fail(err)
		return
	}
	enabled := make(map[unit_model.Type]bool, len(stored.Units))
	for _, u := range stored.Units {
		enabled[u.Type] = true
	}
	missing, left := 0, 0
	for _, u := range units {
		if !enabled[u.Type] {
			missing++
		}
	}
	for _, t := range deleted {
		if enabled[t] {
			left++
		}
	}
	span.Span.SetAttributes(
		attribute.Int64("units_requested_missing_after", int64(missing)),
		attribute.Int64("disabled_units_left", int64(left)),
	)
}

// logRepoStored logs the repository's state as stored after the write, read back by id, and whether its owner and name still resolve
func logRepoStored(ctx *context.Context) {
	span := repotrace.CurrentRepoHandler(ctx)
	repo := ctx.Repo.Repository
	byName, err := repo_model.GetRepositoryByOwnerAndName(ctx, ctx.Repo.Owner.Name, repo.Name)
	if err != nil && !repo_model.IsErrRepoNotExist(err) {
		span.Fail(err)
	}
	span.Span.SetAttributes(attribute.Bool("repo_exists_after", byName != nil))
	stored, err := repo_model.GetRepositoryByID(ctx, repo.ID)
	if err != nil {
		if !repo_model.IsErrRepoNotExist(err) {
			span.Fail(err)
		}
		return
	}
	span.Span.SetAttributes(
		attribute.Bool("repo_private_after", stored.IsPrivate),
		attribute.Bool("repo_archived_after", stored.IsArchived),
		attribute.Bool("repo_is_mirror_after", stored.IsMirror),
		attribute.Bool("repo_is_fork_after", stored.IsFork),
		attribute.Int64("repo_status_after", int64(stored.Status)),
		attribute.Int64("repo_owner_id_after", stored.OwnerID),
	)
}

// logAvatarStored logs whether the repository has a custom avatar as stored after the write
func logAvatarStored(ctx *context.Context) {
	span := repotrace.CurrentRepoHandler(ctx)
	stored, err := repo_model.GetRepositoryByID(ctx, ctx.Repo.Repository.ID)
	if err != nil {
		span.Fail(err)
		return
	}
	span.Span.SetAttributes(attribute.Bool("repo_avatar_set_after", stored.Avatar != ""))
}

func actionsUnitConfig(ctx *context.Context) (*repo_model.ActionsConfig, error) {
	stored, err := repo_model.GetRepositoryByID(ctx, ctx.Repo.Repository.ID)
	if err != nil {
		return nil, err
	}
	u, err := stored.GetUnit(ctx, unit_model.TypeActions)
	if err != nil {
		return nil, err
	}
	return u.ActionsConfig(), nil
}

// logCollaborativeOwnerStored logs whether the user is a collaborative owner as stored after the write
func logCollaborativeOwnerStored(ctx *context.Context, span *repotrace.Handler, userID int64) {
	cfg, err := actionsUnitConfig(ctx)
	if err != nil {
		span.Fail(err)
		return
	}
	span.Span.SetAttributes(attribute.Bool("collaborative_owner_listed_after", cfg.IsCollaborativeOwner(userID)))
}

// logPublicAccessStored counts, after the write, the repository's units open to anonymous or signed-in users, and those open for writing other than the wiki
func logPublicAccessStored(ctx *context.Context, span *repotrace.Handler) {
	open, err := db.GetEngine(ctx).Table("repo_unit").Where("repo_id = ? AND (anonymous_access_mode > 0 OR everyone_access_mode > 0)", ctx.Repo.Repository.ID).Count()
	if err != nil {
		span.Fail(err)
		return
	}
	writable, err := db.GetEngine(ctx).Table("repo_unit").Where("repo_id = ? AND everyone_access_mode >= 2 AND type <> ?", ctx.Repo.Repository.ID, unit_model.TypeWiki).Count()
	if err != nil {
		span.Fail(err)
		return
	}
	span.Span.SetAttributes(attribute.Int64("public_units_after", open), attribute.Int64("public_writable_non_wiki_units_after", writable))
}
