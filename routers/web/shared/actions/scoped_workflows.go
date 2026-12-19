// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package actions

import (
	"errors"
	"net/http"
	"slices"
	"strings"

	actions_model "gitea.dev/models/actions"
	repo_model "gitea.dev/models/repo"
	actions_module "gitea.dev/modules/actions"
	"gitea.dev/modules/actions/jobparser"
	"gitea.dev/modules/container"
	"gitea.dev/modules/log"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/templates"
	"gitea.dev/modules/util"
	shared_user "gitea.dev/routers/web/shared/user"
	"gitea.dev/routers/web/webop"
	actions_service "gitea.dev/services/actions"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
)

// startScopedWorkflowOp opens web_shared_write for a scoped workflow change, with the scope the page resolved.
func startScopedWorkflowOp(ctx *context.Context, action string) (*webop.Op, *scopedWorkflowsCtx) {
	op := webop.StartWebOp(ctx, "web_shared_write",
		attribute.String("shared_action", action),
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin),
	)
	swCtx, err := getScopedWorkflowsCtx(ctx)
	if err != nil {
		op.Fail(err)
		ctx.ServerError("getScopedWorkflowsCtx", err)
		return op, nil
	}
	if ctx.Written() {
		op.Outcome("failed")
		return op, nil
	}
	op.SetWebAttrs(attribute.Int64("scope_owner_id", swCtx.OwnerID), attribute.Int64("scope_repo_id", 0), attribute.Bool("scope_is_global", swCtx.IsGlobal))
	return op, swCtx
}

// setScopedSourceAfter reads back whether the source is registered for the scope and how many workflow configs it keeps.
func setScopedSourceAfter(ctx *context.Context, op *webop.Op, ownerID, repoID int64) {
	src, err := actions_model.GetScopedWorkflowSource(ctx, ownerID, repoID)
	switch {
	case err == nil:
		op.SetWebAttrs(attribute.Bool("scoped_source_registered_after", true), attribute.Int64("scoped_workflow_configs_after", int64(len(src.WorkflowConfigs))))
	case errors.Is(err, util.ErrNotExist):
		op.SetWebAttrs(attribute.Bool("scoped_source_registered_after", false))
	default:
		op.Error(err)
	}
}

const (
	tplOrgScopedWorkflows   templates.TplName = "org/settings/actions"
	tplUserScopedWorkflows  templates.TplName = "user/settings/actions"
	tplAdminScopedWorkflows templates.TplName = "admin/actions"
)

type scopedWorkflowsCtx struct {
	OwnerID      int64 // 0 = instance-level
	IsOrg        bool
	IsUser       bool
	IsGlobal     bool
	Template     templates.TplName
	RedirectLink string
	// SearchUID is the uid passed to the repo-search box. For org/user it scopes the search to that owner;
	// for admin (0) it searches all repos and therefore requires admin access on the route.
	SearchUID int64
}

func getScopedWorkflowsCtx(ctx *context.Context) (*scopedWorkflowsCtx, error) {
	if ctx.Data["PageIsOrgSettings"] == true {
		if _, err := shared_user.RenderUserOrgHeader(ctx); err != nil {
			ctx.ServerError("RenderUserOrgHeader", err)
			return nil, nil //nolint:nilnil // error is already handled by ctx.ServerError
		}
		return &scopedWorkflowsCtx{
			OwnerID:      ctx.Org.Organization.ID,
			IsOrg:        true,
			Template:     tplOrgScopedWorkflows,
			RedirectLink: ctx.Org.OrgLink + "/settings/actions/scoped-workflows",
			SearchUID:    ctx.Org.Organization.ID,
		}, nil
	}

	if ctx.Data["PageIsUserSettings"] == true {
		return &scopedWorkflowsCtx{
			OwnerID:      ctx.Doer.ID,
			IsUser:       true,
			Template:     tplUserScopedWorkflows,
			RedirectLink: setting.AppSubURL + "/user/settings/actions/scoped-workflows",
			SearchUID:    ctx.Doer.ID,
		}, nil
	}

	if ctx.Data["PageIsAdmin"] == true {
		return &scopedWorkflowsCtx{
			OwnerID:      0,
			IsGlobal:     true,
			Template:     tplAdminScopedWorkflows,
			RedirectLink: setting.AppSubURL + "/-/admin/actions/scoped-workflows",
			SearchUID:    0,
		}, nil
	}

	return nil, errors.New("unable to set scoped workflows context")
}

// scopedWorkflowInfo is one scoped workflow shown on the settings page, merged with its stored merge-gate config.
type scopedWorkflowInfo struct {
	EntryName   string
	DisplayName string
	Required    bool
	Patterns    string   // newline-joined stored status-check patterns (kept even when not required, as history)
	Contexts    []string // the commit-status contexts this workflow is expected to post, to preview which patterns match
	Missing     bool     // the workflow file no longer exists on the source default branch, but a stored config lingers and must stay clearable
}

// scopedWorkflowSourceView is the per-source data shown on the settings page.
type scopedWorkflowSourceView struct {
	Repo                *repo_model.Repository
	ScopedWorkflowInfos []scopedWorkflowInfo
}

func ScopedWorkflows(ctx *context.Context) {
	ctx.Data["Title"] = ctx.Tr("actions.scoped_workflows")
	ctx.Data["PageType"] = "scoped-workflows"
	ctx.Data["PageIsSharedSettingsScopedWorkflows"] = true

	op := webop.StartWebOp(ctx, "web_scoped_workflows_page", attribute.Int64("actor_id", ctx.Doer.ID), attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin))
	defer op.End()
	swCtx, err := getScopedWorkflowsCtx(ctx)
	if err != nil {
		op.Fail(err)
		ctx.ServerError("getScopedWorkflowsCtx", err)
		return
	}
	if ctx.Written() {
		return
	}
	op.SetWebAttrs(attribute.Int64("scope_owner_id", swCtx.OwnerID), attribute.Bool("scope_is_global", swCtx.IsGlobal))

	switch {
	case swCtx.IsOrg:
		ctx.Data["ScopedWorkflowsDesc"] = ctx.Tr("actions.scoped_workflows.desc_org")
	case swCtx.IsUser:
		ctx.Data["ScopedWorkflowsDesc"] = ctx.Tr("actions.scoped_workflows.desc_user")
	default: // instance-level
		ctx.Data["ScopedWorkflowsDesc"] = ctx.Tr("actions.scoped_workflows.desc_global")
	}

	sources, err := actions_model.GetScopedWorkflowSourcesByOwner(ctx, swCtx.OwnerID)
	if err != nil {
		op.Fail(err)
		ctx.ServerError("GetScopedWorkflowSourcesByOwner", err)
		return
	}

	views := make([]*scopedWorkflowSourceView, 0, len(sources))
	var configsStored, configRowsListed, sourcesUnloaded int64
	for _, src := range sources {
		for _, cfg := range src.WorkflowConfigs {
			if cfg != nil {
				configsStored++
			}
		}
		repo, err := repo_model.GetRepositoryByID(ctx, src.SourceRepoID)
		if err != nil {
			sourcesUnloaded++
			log.Error("scoped workflows settings: load source repo %d: %v", src.SourceRepoID, err)
			continue
		}
		infos := listSourceScopedWorkflowFiles(ctx, repo, src.WorkflowConfigs)
		for _, info := range infos {
			if src.WorkflowConfigs[info.EntryName] != nil {
				configRowsListed++
			}
		}
		views = append(views, &scopedWorkflowSourceView{
			Repo:                repo,
			ScopedWorkflowInfos: infos,
		})
	}
	op.SetWebAttrs(
		attribute.Int64("scoped_sources_found", int64(len(sources))),
		attribute.Int64("scoped_sources_listed", int64(len(views))),
		attribute.Int64("scoped_sources_unloaded", sourcesUnloaded),
		attribute.Int64("scoped_workflow_configs_stored", configsStored),
		attribute.Int64("scoped_workflow_config_rows_listed", configRowsListed),
	)
	op.Outcome("shown")

	ctx.Data["ScopedWorkflowSources"] = views
	ctx.Data["RepoSearchUID"] = swCtx.SearchUID
	// owner/user scopes the repo search to the owner (exclusive);
	// instance-level (admin) searches all repos and so must submit owner/name to disambiguate the selection across owners.
	ctx.Data["ScopedWorkflowsSearchExclusive"] = !swCtx.IsGlobal
	ctx.Data["ScopedWorkflowsSearchFullName"] = swCtx.IsGlobal
	ctx.Data["RedirectLink"] = swCtx.RedirectLink
	ctx.Data["ScopedWorkflowDirs"] = strings.Join(setting.Actions.ScopedWorkflowDirs, ", ")
	ctx.HTML(http.StatusOK, swCtx.Template)
}

// parsePatternLines splits a textarea value into trimmed, non-empty status-check patterns (one per line).
func parsePatternLines(raw string) []string {
	var patterns []string
	for line := range strings.SplitSeq(raw, "\n") {
		if p := strings.TrimSpace(line); p != "" {
			patterns = append(patterns, p)
		}
	}
	return patterns
}

// deriveScopedStatusContexts returns the commit-status contexts a scoped workflow is expected to post on a consumer:
// "<source FullName>: <display> / <job> (<event>)" for each parsed job (matrix-expanded, matching run creation) and triggering event.
// Job names that depend on run-context expressions cannot resolve here (no run context) and appear as authored; a glob pattern still matches them.
func deriveScopedStatusContexts(prefix, displayName string, content []byte, events []*jobparser.Event) []string {
	parsed, err := jobparser.Parse(content)
	if err != nil {
		return nil
	}
	eventNames := make([]string, 0, len(events))
	for _, e := range events {
		// only events whose runs post a commit status can be a required check; workflow_dispatch, schedule, etc. post none.
		if actions_module.ShouldEventCreateCommitStatus(e.Name) {
			eventNames = append(eventNames, e.Name)
		}
	}
	seen := make(container.Set[string])
	contexts := make([]string, 0, len(parsed)*len(eventNames))
	for _, sw := range parsed {
		_, job := sw.Job()
		if job == nil {
			continue
		}
		jobName := job.DisplayName()
		for _, ev := range eventNames {
			ctxName := actions_module.ScopedWorkflowStatusContextName(prefix, displayName, jobName, ev)
			if seen.Contains(ctxName) {
				continue
			}
			seen.Add(ctxName)
			contexts = append(contexts, ctxName)
		}
	}
	return contexts
}

func listSourceScopedWorkflowFiles(ctx *context.Context, repo *repo_model.Repository, configs map[string]*actions_model.ScopedWorkflowConfig) []scopedWorkflowInfo {
	rendered := make(container.Set[string], len(configs))
	files := make([]scopedWorkflowInfo, 0, len(configs))

	// An empty source repo (or one that fails to parse) has no live workflow files, but a previously-saved config may still linger;
	// fall through to surface those as orphan rows below so they remain clearable.
	if !repo.IsEmpty {
		_, parsed, err := actions_service.LoadParsedScopedWorkflows(ctx, repo)
		if err != nil {
			log.Error("scoped workflows settings: parse %s: %v", repo.FullName(), err)
		} else {
			for _, p := range parsed {
				info := scopedWorkflowInfo{
					EntryName:   p.EntryName,
					DisplayName: p.DisplayName,
					Contexts:    deriveScopedStatusContexts(repo.FullName(), p.DisplayName, p.Content, p.Events),
				}
				if cfg := configs[p.EntryName]; cfg != nil {
					info.Required = cfg.Required
					info.Patterns = strings.Join(cfg.Patterns, "\n")
				}
				rendered.Add(p.EntryName)
				files = append(files, info)
			}
		}
	}

	// Surface configs whose workflow file no longer exists on the source default branch as orphan rows.
	// A required orphan still gates merges (must-present), so the owner/admin must be able to see and clear it;
	// otherwise the only escape would be removing the whole source registration.
	orphans := make([]scopedWorkflowInfo, 0, len(configs))
	for name, cfg := range configs {
		if cfg == nil || rendered.Contains(name) {
			continue
		}
		orphans = append(orphans, scopedWorkflowInfo{
			EntryName:   name,
			DisplayName: name,
			Required:    cfg.Required,
			Patterns:    strings.Join(cfg.Patterns, "\n"),
			Missing:     true,
		})
	}
	// map iteration order is random; sort orphans for a stable settings page
	slices.SortFunc(orphans, func(a, b scopedWorkflowInfo) int { return strings.Compare(a.EntryName, b.EntryName) })
	return append(files, orphans...)
}

func ScopedWorkflowAdd(ctx *context.Context) {
	op, swCtx := startScopedWorkflowOp(ctx, "scoped_workflow_add")
	defer op.End()
	if swCtx == nil {
		return
	}

	var err error
	repoName := ctx.FormString("repo_name")
	var repo *repo_model.Repository
	if swCtx.IsGlobal {
		// instance-level: the source may be any repo on the instance, identified by owner/name
		ownerName, name, ok := strings.Cut(repoName, "/")
		if !ok {
			op.Outcome("refused_not_found")
			ctx.JSONError(ctx.Tr("actions.scoped_workflows.source.not_found"))
			return
		}
		repo, err = repo_model.GetRepositoryByOwnerAndName(ctx, ownerName, name)
	} else {
		// owner-level: resolve within the owner, which also enforces that the source is one of the owner's own repositories
		repo, err = repo_model.GetRepositoryByName(ctx, swCtx.OwnerID, repoName)
	}
	if err != nil {
		if repo_model.IsErrRepoNotExist(err) {
			op.Outcome("refused_not_found")
		} else {
			op.Fail(err) // answered as not found though the lookup broke
		}
		ctx.JSONError(ctx.Tr("actions.scoped_workflows.source.not_found"))
		return
	}
	op.SetWebAttrs(attribute.Int64("item_id", repo.ID), attribute.Int64("item_repo_id", repo.ID), attribute.Int64("item_owner_id", repo.OwnerID))

	if err := actions_model.AddScopedWorkflowSource(ctx, swCtx.OwnerID, repo.ID); err != nil {
		op.Fail(err)
		ctx.ServerError("AddScopedWorkflowSource", err)
		return
	}
	setScopedSourceAfter(ctx, op, swCtx.OwnerID, repo.ID)
	op.Outcome("done")
	ctx.Flash.Success(ctx.Tr("actions.scoped_workflows.source.add_success"))
	ctx.JSONRedirect(swCtx.RedirectLink)
}

func ScopedWorkflowSetRequired(ctx *context.Context) {
	op, swCtx := startScopedWorkflowOp(ctx, "scoped_workflow_set_required")
	defer op.End()
	if swCtx == nil {
		return
	}

	repoID := ctx.FormInt64("repo_id")
	op.SetWebAttrs(attribute.Int64("item_id", repoID), attribute.Int64("item_repo_id", repoID))

	// the source must be registered for this owner
	src, err := actions_model.GetScopedWorkflowSource(ctx, swCtx.OwnerID, repoID)
	if err != nil {
		if errors.Is(err, util.ErrNotExist) {
			op.Outcome("refused_not_found")
			ctx.JSONError(ctx.Tr("actions.scoped_workflows.source.not_found"))
		} else {
			op.Fail(err)
			ctx.ServerError("GetScopedWorkflowSource", err)
		}
		return
	}
	op.SetWebAttrs(attribute.Int64("scoped_source_owner_id", src.OwnerID))

	// Live workflow entry names on the source default branch, used to distinguish orphan configs (whose workflow file no longer exists) from live ones.
	sourceRepo, err := repo_model.GetRepositoryByID(ctx, repoID)
	if err != nil {
		op.Fail(err)
		ctx.ServerError("GetRepositoryByID", err)
		return
	}
	op.SetWebAttrs(attribute.Int64("item_owner_id", sourceRepo.OwnerID))
	liveSet := make(container.Set[string])
	if !sourceRepo.IsEmpty { // an empty source has no live workflows
		_, parsed, err := actions_service.LoadParsedScopedWorkflows(ctx, sourceRepo)
		if err != nil {
			op.Fail(err)
			ctx.ServerError("LoadParsedScopedWorkflows", err)
			return
		}
		for _, p := range parsed {
			liveSet.Add(p.EntryName)
		}
	}

	// Every workflow row submits its ID in workflow_ids and its patterns (one per line) in required_patterns[<id>];
	// checked rows additionally submit their ID in required_workflow_ids.
	// A required workflow must have at least one pattern.
	requiredSet := make(container.Set[string])
	for _, workflowID := range ctx.FormStrings("required_workflow_ids") {
		requiredSet.Add(workflowID)
	}
	configs := make(map[string]*actions_model.ScopedWorkflowConfig)
	op.SetWebAttrs(attribute.Int64("scoped_workflows_submitted", int64(len(ctx.FormStrings("workflow_ids")))), attribute.Int64("scoped_workflows_required_requested", int64(len(requiredSet))))
	for _, workflowID := range ctx.FormStrings("workflow_ids") {
		patterns := parsePatternLines(ctx.FormString("required_patterns[" + workflowID + "]"))
		required := requiredSet.Contains(workflowID)
		if required && len(patterns) == 0 {
			op.Outcome("refused_form_invalid")
			ctx.JSONError(ctx.Tr("actions.scoped_workflows.required.patterns_empty"))
			return
		}
		// Keep a config only if it is required, or it is a still-existing.
		// An orphan (file no longer in the source) that is not required is dropped.
		if required || (liveSet.Contains(workflowID) && len(patterns) > 0) {
			configs[workflowID] = &actions_model.ScopedWorkflowConfig{Required: required, Patterns: patterns}
		}
	}
	var requiredKept int64
	for _, cfg := range configs {
		if cfg.Required {
			requiredKept++
		}
	}
	op.SetWebAttrs(attribute.Int64("scoped_workflow_configs_written", int64(len(configs))), attribute.Int64("scoped_workflows_required_written", requiredKept))
	if err := actions_model.SetScopedWorkflowSourceConfigs(ctx, swCtx.OwnerID, repoID, configs); err != nil {
		op.Fail(err)
		ctx.ServerError("SetScopedWorkflowSourceConfigs", err)
		return
	}
	setScopedSourceAfter(ctx, op, swCtx.OwnerID, repoID)
	op.Outcome("done")
	ctx.Flash.Success(ctx.Tr("actions.scoped_workflows.required.update_success"))
	ctx.JSONRedirect(swCtx.RedirectLink)
}

func ScopedWorkflowRemove(ctx *context.Context) {
	op, swCtx := startScopedWorkflowOp(ctx, "scoped_workflow_remove")
	defer op.End()
	if swCtx == nil {
		return
	}

	repoID := ctx.FormInt64("repo_id")
	op.SetWebAttrs(attribute.Int64("item_id", repoID), attribute.Int64("item_repo_id", repoID))
	if err := actions_model.RemoveScopedWorkflowSource(ctx, swCtx.OwnerID, repoID); err != nil {
		op.Fail(err)
		ctx.ServerError("RemoveScopedWorkflowSource", err)
		return
	}
	setScopedSourceAfter(ctx, op, swCtx.OwnerID, repoID)
	op.Outcome("done")
	ctx.Flash.Success(ctx.Tr("actions.scoped_workflows.source.remove_success"))
	ctx.JSONRedirect(swCtx.RedirectLink)
}
