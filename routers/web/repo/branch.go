// Copyright 2014 The Gogs Authors. All rights reserved.
// Copyright 2018 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	git_model "gitea.dev/models/git"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unit"
	"gitea.dev/modules/git"
	"gitea.dev/modules/log"
	"gitea.dev/modules/optional"
	repo_module "gitea.dev/modules/repository"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/templates"
	"gitea.dev/modules/util"
	"gitea.dev/modules/web"
	"gitea.dev/routers/utils"
	"gitea.dev/routers/web/repo/repotrace"
	"gitea.dev/services/context"
	"gitea.dev/services/forms"
	pull_service "gitea.dev/services/pull"
	release_service "gitea.dev/services/release"
	repo_service "gitea.dev/services/repository"

	"go.opentelemetry.io/otel/attribute"
)

const (
	tplBranch templates.TplName = "repo/branch/list"
)

// Branches render repository branch page
func Branches(ctx *context.Context) {
	span := repotrace.StartPageView(ctx, "branches", unit.TypeCode)
	defer span.End()

	ctx.Data["Title"] = "Branches"
	ctx.Data["AllowsPulls"] = ctx.Repo.Repository.AllowsPulls(ctx)
	ctx.Data["IsWriter"] = ctx.Repo.Permission.CanWrite(unit.TypeCode)
	ctx.Data["IsMirror"] = ctx.Repo.Repository.IsMirror
	// TODO: Can be replaced by ctx.Repo.PullRequestCtx.CanCreateNewPull()
	ctx.Data["CanPull"] = ctx.Repo.Permission.CanWrite(unit.TypeCode) ||
		(ctx.IsSigned && repo_model.HasForkedRepo(ctx, ctx.Doer.ID, ctx.Repo.Repository.ID))
	ctx.Data["PageIsViewCode"] = true
	ctx.Data["PageIsBranches"] = true

	page := max(ctx.FormInt("page"), 1)
	pageSize := setting.Git.BranchesRangeSize

	kw := ctx.FormString("q")

	defaultBranchOptional, branches, branchesCount, err := repo_service.LoadBranches(ctx, ctx.Repo.Repository, ctx.Repo.GitRepo, optional.None[bool](), kw, page, pageSize)
	if err != nil {
		ctx.ServerError("LoadBranches", err)
		return
	}

	commitIDs := make([]string, 0, len(branches)+1)
	if defaultBranchOptional != nil {
		commitIDs = append(commitIDs, defaultBranchOptional.DBBranch.CommitID)
	}
	for _, branch := range branches {
		commitIDs = append(commitIDs, branch.DBBranch.CommitID)
	}

	commitStatuses, err := git_model.GetLatestCommitStatusForRepoCommitIDs(ctx, ctx.Repo.Repository.ID, commitIDs)
	if err != nil {
		ctx.ServerError("LoadBranches", err)
		return
	}

	commitStatus := make(map[string]*git_model.CommitStatus)
	for commitID, cs := range commitStatuses {
		git_model.CommitStatusesApplyDoerPermission(ctx, ctx.Doer, cs)
		commitStatus[commitID] = git_model.CalcCommitStatus(cs)
	}

	ctx.Data["Keyword"] = kw
	ctx.Data["Branches"] = branches
	ctx.Data["CommitStatus"] = commitStatus
	ctx.Data["CommitStatuses"] = commitStatuses
	ctx.Data["DefaultBranchBranch"] = defaultBranchOptional
	pager := context.NewPagerBuilder(ctx).TotalCount(branchesCount).PerPageLimit(pageSize).CurPage(page).Build()
	ctx.Data["Page"] = pager
	ctx.HTML(http.StatusOK, tplBranch)
}

func DeleteBranchPost(ctx *context.Context) {
	span := repotrace.StartCodeWrite(ctx, "delete_branch")
	defer span.End()

	branchName := ctx.FormString("name")
	span.Span.SetAttributes(attribute.String("branch_name", branchName), attribute.String("repo_default_branch", ctx.Repo.Repository.DefaultBranch))
	err := repo_service.DeleteBranch(ctx, ctx.Doer, ctx.Repo.Repository, ctx.Repo.GitRepo, branchName)
	logBranchExistsAfter(ctx, branchName)
	switch {
	case err == nil:
		ctx.Flash.Success(ctx.Tr("repo.branch.deletion_success", branchName))
		ctx.JSONRedirect("")
	case git.IsErrBranchNotExist(err):
		span.Refuse("branch_not_found")
		ctx.JSONError(ctx.Tr("repo.branch.deletion_failed", branchName))
	case errors.Is(err, repo_service.ErrBranchIsDefault):
		span.Refuse("default_branch")
		ctx.JSONError(ctx.Tr("repo.branch.default_deletion_failed", branchName))
	case errors.Is(err, git_model.ErrBranchIsProtected):
		span.Refuse("protected_branch")
		ctx.JSONError(ctx.Tr("repo.branch.protected_deletion_failed", branchName))
	default:
		span.Fail(err)
		log.Error("DeleteBranch: %v", err)
		ctx.JSONError(ctx.Tr("repo.branch.deletion_failed", branchName))
	}
}

func RestoreBranchPost(ctx *context.Context) {
	span := repotrace.StartCodeWrite(ctx, "branch_restore")
	defer span.End()

	branchID := ctx.FormInt64("branch_id")
	span.Span.SetAttributes(attribute.Int64("branch_id", branchID))

	deletedBranch, err := git_model.GetDeletedBranchByID(ctx, ctx.Repo.Repository.ID, branchID)
	if err != nil {
		if errorUnwrapsForUser(err) {
			span.Refuse("branch_not_found")
		} else {
			span.Fail(err)
		}
		ctx.JSONErrorAuto(err)
		return
	}
	span.Span.SetAttributes(attribute.String("branch_name", deletedBranch.Name), attribute.Int64("branch_repo_id", deletedBranch.RepoID))

	if err := git.PushManaged(ctx, ctx.Repo.Repository, ctx.Repo.Repository, git.PushOptions{
		Branch: fmt.Sprintf("%s:%s%s", deletedBranch.CommitID, git.BranchPrefix, deletedBranch.Name),
		Env:    repo_module.PushingEnvironment(ctx.Doer, ctx.Repo.Repository),
	}); err != nil {
		if strings.Contains(err.Error(), "already exists") {
			span.Refuse("branch_exists")
			log.Debug("RestoreBranch: Can't restore branch '%s', since one with same name already exist", deletedBranch.Name)
			ctx.JSONError(ctx.Tr("repo.branch.already_exists", deletedBranch.Name))
			return
		}
		span.Fail(err)
		log.Error("RestoreBranch: CreateBranch: %v", err)
		ctx.JSONError(ctx.Tr("repo.branch.restore_failed", deletedBranch.Name))
		return
	}

	objectFormat := git.ObjectFormatFromName(ctx.Repo.Repository.ObjectFormatName)

	// Don't return error below this
	if err := repo_service.PushUpdates(
		&repo_module.PushUpdateOptions{
			RefFullName:  git.RefNameFromBranch(deletedBranch.Name),
			OldCommitID:  objectFormat.EmptyObjectID().String(),
			NewCommitID:  deletedBranch.CommitID,
			PusherID:     ctx.Doer.ID,
			PusherName:   ctx.Doer.Name,
			RepoUserName: ctx.Repo.Owner.Name,
			RepoName:     ctx.Repo.Repository.Name,
		}); err != nil {
		span.Fail(err)
		log.Error("RestoreBranch: Update: %v", err)
	}
	logBranchExistsAfter(ctx, deletedBranch.Name)

	ctx.Flash.Success(ctx.Tr("repo.branch.restore_success", deletedBranch.Name))
	ctx.JSONRedirect("")
}

// CreateBranch creates new branch in repository
func CreateBranch(ctx *context.Context) {
	span := repotrace.StartCodeWrite(ctx, "create_branch")
	defer span.End()

	form := web.GetForm[*forms.NewBranchForm](ctx)
	span.Span.SetAttributes(attribute.String("branch_name", form.NewBranchName), attribute.Bool("create_tag_requested", form.CreateTag))
	if !ctx.Repo.CanCreateBranch() {
		span.Refuse("cannot_create_branch")
		ctx.NotFound(nil)
		return
	}

	if ctx.HasError() {
		ctx.Flash.Error(ctx.GetErrMsg())
		ctx.Redirect(ctx.Repo.RepoLink + "/src/" + ctx.Repo.RefTypeNameSubURL())
		return
	}

	var err error

	if form.CreateTag {
		target := ctx.Repo.CommitID
		if ctx.Repo.RefFullName.IsBranch() {
			target = ctx.Repo.BranchName
		}
		err = release_service.CreateNewTag(ctx, ctx.Doer, ctx.Repo.Repository, target, form.NewBranchName, "")
	} else if ctx.Repo.RefFullName.IsBranch() {
		err = repo_service.CreateNewBranch(ctx, ctx.Doer, ctx.Repo.Repository, ctx.Repo.GitRepo, ctx.Repo.BranchName, form.NewBranchName)
	} else {
		err = repo_service.CreateNewBranchFromCommit(ctx, ctx.Doer, ctx.Repo.Repository, ctx.Repo.GitRepo, ctx.Repo.CommitID, form.NewBranchName)
	}
	if err != nil {
		span.Refuse("ref_not_created")
		if release_service.IsErrProtectedTagName(err) {
			ctx.Flash.Error(ctx.Tr("repo.release.tag_name_protected"))
			ctx.Redirect(ctx.Repo.RepoLink + "/src/" + ctx.Repo.RefTypeNameSubURL())
			return
		}

		if e, ok := err.(release_service.ErrTagAlreadyExists); ok {
			ctx.Flash.Error(ctx.Tr("repo.branch.tag_collision", e.TagName))
			ctx.Redirect(ctx.Repo.RepoLink + "/src/" + ctx.Repo.RefTypeNameSubURL())
			return
		}
		if git_model.IsErrBranchAlreadyExists(err) || git.IsErrPushOutOfDate(err) {
			ctx.Flash.Error(ctx.Tr("repo.branch.branch_already_exists", form.NewBranchName))
			ctx.Redirect(ctx.Repo.RepoLink + "/src/" + ctx.Repo.RefTypeNameSubURL())
			return
		}
		if e, ok := err.(git_model.ErrBranchNameConflict); ok {
			ctx.Flash.Error(ctx.Tr("repo.branch.branch_name_conflict", form.NewBranchName, e.BranchName))
			ctx.Redirect(ctx.Repo.RepoLink + "/src/" + ctx.Repo.RefTypeNameSubURL())
			return
		}
		if e, ok := err.(*git.ErrPushRejected); ok {
			if len(e.Message) == 0 {
				ctx.Flash.Error(ctx.Tr("repo.editor.push_rejected_no_message"))
			} else {
				flashError, err := ctx.RenderToHTML(tplAlertDetails, map[string]any{
					"Message": ctx.Tr("repo.editor.push_rejected"),
					"Summary": ctx.Tr("repo.editor.push_rejected_summary"),
					"Details": utils.EscapeFlashErrorString(e.Message),
				})
				if err != nil {
					ctx.ServerError("UpdatePullRequest.HTMLString", err)
					return
				}
				ctx.Flash.Error(flashError)
			}
			ctx.Redirect(ctx.Repo.RepoLink + "/src/" + ctx.Repo.RefTypeNameSubURL())
			return
		}

		ctx.ServerError("CreateNewBranch", err)
		return
	}
	if form.CreateTag {
		has, err := repo_model.IsReleaseExist(ctx, ctx.Repo.Repository.ID, form.NewBranchName)
		span.Fail(err)
		span.Span.SetAttributes(attribute.Bool("ref_exists_after", has))
	} else {
		logBranchExistsAfter(ctx, form.NewBranchName)
	}

	if form.CreateTag {
		ctx.Flash.Success(ctx.Tr("repo.tag.create_success", form.NewBranchName))
		ctx.Redirect(ctx.Repo.RepoLink + "/src/tag/" + util.PathEscapeSegments(form.NewBranchName))
		return
	}

	ctx.Flash.Success(ctx.Tr("repo.branch.create_success", form.NewBranchName))
	ctx.Redirect(ctx.Repo.RepoLink + "/src/branch/" + util.PathEscapeSegments(form.NewBranchName) + "/" + util.PathEscapeSegments(form.CurrentPath))
}

func MergeUpstream(ctx *context.Context) {
	span := repotrace.StartCodeWrite(ctx, "merge_upstream")
	defer span.End()

	branchName := ctx.FormString("branch")
	span.Span.SetAttributes(attribute.String("branch_name", branchName))
	_, err := repo_service.MergeUpstream(ctx, ctx.Doer, ctx.Repo.Repository, branchName, false)
	if err != nil {
		if errors.Is(err, util.ErrNotExist) || errors.Is(err, util.ErrPermissionDenied) {
			span.Refuse("not_found_or_denied")
			ctx.JSONErrorNotFound()
			return
		} else if pull_service.IsErrMergeConflicts(err) {
			span.Refuse("merge_conflict")
			ctx.JSONError(ctx.Tr("repo.pulls.merge_conflict"))
			return
		} else if pull_service.IsErrMergeUnrelatedHistories(err) {
			span.Refuse("unrelated_histories")
			ctx.JSONError(ctx.Tr("repo.pulls.unrelated_histories"))
			return
		}
		ctx.ServerError("MergeUpstream", err)
		return
	}
	ctx.JSONRedirect("")
}
