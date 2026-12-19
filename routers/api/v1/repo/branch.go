// Copyright 2016 The Gogs Authors. All rights reserved.
// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"cmp"
	"errors"
	"net/http"
	"slices"
	"strings"

	audit_model "gitea.dev/models/audit"
	"gitea.dev/models/db"
	git_model "gitea.dev/models/git"
	"gitea.dev/models/organization"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unit"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/git"
	"gitea.dev/modules/optional"
	repo_module "gitea.dev/modules/repository"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/util"
	"gitea.dev/modules/web"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/audit"
	"gitea.dev/services/context"
	"gitea.dev/services/convert"
	pull_service "gitea.dev/services/pull"
	release_service "gitea.dev/services/release"
	repo_service "gitea.dev/services/repository"

	"go.opentelemetry.io/otel/attribute"
)

// GetBranch get a branch of a repository
func GetBranch(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/branches/{branch} repository repoGetBranch
	// ---
	// summary: Retrieve a specific branch from a repository, including its effective branch protection
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repo
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repo
	//   type: string
	//   required: true
	// - name: branch
	//   in: path
	//   description: branch to get
	//   type: string
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/Branch"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_read", attribute.String("api_operation", "repo.GetBranch"))
	defer span.End()

	branchName := ctx.PathParam("*")

	exist, err := git_model.IsBranchExist(ctx, ctx.Repo.Repository.ID, branchName)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	} else if !exist {
		ctx.APIErrorNotFound()
		return
	}

	c, err := ctx.Repo.GitRepo.GetBranchCommit(ctx, branchName)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	branchProtection, err := git_model.GetFirstMatchProtectedBranchRule(ctx, ctx.Repo.Repository.ID, branchName)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	br, err := convert.ToBranch(ctx, ctx.Repo.Repository, branchName, c, branchProtection, ctx.Doer, ctx.Repo.Permission.IsAdmin())
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	ctx.JSON(http.StatusOK, br)
}

// DeleteBranch get a branch of a repository
func DeleteBranch(ctx *context.APIContext) {
	// swagger:operation DELETE /repos/{owner}/{repo}/branches/{branch} repository repoDeleteBranch
	// ---
	// summary: Delete a specific branch from a repository
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repo
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repo
	//   type: string
	//   required: true
	// - name: branch
	//   in: path
	//   description: branch to delete
	//   type: string
	//   required: true
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "403":
	//     "$ref": "#/responses/error"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "423":
	//     "$ref": "#/responses/repoArchivedError"
	span := utils.StartAPISpan(ctx, "api_repo_delete_branch")
	defer span.End()
	logRepoGitGate(span, ctx.Repo.Repository)

	if ctx.Repo.Repository.IsEmpty {
		span.Outcome("refused_repo_empty")
		ctx.APIError(http.StatusNotFound, "Git Repository is empty.")
		return
	}

	if ctx.Repo.Repository.IsMirror {
		span.Outcome("refused_repo_mirror")
		ctx.APIError(http.StatusForbidden, "Git Repository is a mirror.")
		return
	}

	branchName := ctx.PathParam("*")
	span.LogAPIAttrs(attribute.String("branch_name", branchName), attribute.String("default_branch", ctx.Repo.Repository.DefaultBranch),
		attribute.String("default_target_branch", ctx.Repo.Repository.MustGetUnit(ctx, unit.TypePullRequests).PullRequestsConfig().DefaultTargetBranch))

	// check whether branches of this repository has been synced
	totalNumOfBranches, err := db.Count[git_model.Branch](ctx, git_model.FindBranchOptions{
		RepoID:          ctx.Repo.Repository.ID,
		IsDeletedBranch: optional.Some(false),
	})
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	if totalNumOfBranches == 0 { // sync branches immediately because non-empty repository should have at least 1 branch
		_, err = repo_module.SyncRepoBranches(ctx, ctx.Repo.Repository.ID, 0)
		if err != nil {
			ctx.APIErrorInternal(err)
			return
		}
	}

	existed, err := git_model.IsBranchExist(ctx, ctx.Repo.Repository.ID, branchName)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	isProtected, err := git_model.IsBranchProtected(ctx, ctx.Repo.Repository.ID, branchName)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	span.LogAPIAttrs(attribute.Bool("branch_existed", existed), attribute.Bool("branch_is_protected", isProtected))

	err = repo_service.DeleteBranch(ctx, ctx.Doer, ctx.Repo.Repository, ctx.Repo.GitRepo, branchName)
	span.LogAPIAttrs(attribute.Bool("git_branch_exists_after", git.IsBranchExist(ctx, ctx.Repo.Repository, branchName)))
	if err != nil {
		switch {
		case git.IsErrBranchNotExist(err):
			span.Outcome("refused_branch_missing")
			ctx.APIErrorNotFound()
		case errors.Is(err, repo_service.ErrBranchIsDefault):
			span.Outcome("refused_default_branch")
			ctx.APIError(http.StatusForbidden, "can not delete default or pull request target branch")
		case errors.Is(err, git_model.ErrBranchIsProtected):
			span.Outcome("refused_protected")
			ctx.APIError(http.StatusForbidden, "branch protected")
		default:
			ctx.APIErrorInternal(err)
		}
		return
	}

	ctx.Status(http.StatusNoContent)
}

// CreateBranch creates a branch for a user's repository
func CreateBranch(ctx *context.APIContext) {
	// swagger:operation POST /repos/{owner}/{repo}/branches repository repoCreateBranch
	// ---
	// summary: Create a branch
	// consumes:
	// - application/json
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repo
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repo
	//   type: string
	//   required: true
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/CreateBranchRepoOption"
	// responses:
	//   "201":
	//     "$ref": "#/responses/Branch"
	//   "403":
	//     description: The branch is archived or a mirror.
	//   "404":
	//     description: The old branch does not exist.
	//   "409":
	//     description: The branch with the same name already exists.
	//   "423":
	//     "$ref": "#/responses/repoArchivedError"
	span := utils.StartAPISpan(ctx, "api_repo_create_branch")
	defer span.End()
	logRepoGitGate(span, ctx.Repo.Repository)

	if ctx.Repo.Repository.IsEmpty {
		span.Outcome("refused_repo_empty")
		ctx.APIError(http.StatusNotFound, "Git Repository is empty.")
		return
	}

	if ctx.Repo.Repository.IsMirror {
		span.Outcome("refused_repo_mirror")
		ctx.APIError(http.StatusForbidden, "Git Repository is a mirror.")
		return
	}

	opt := web.GetForm[*api.CreateBranchRepoOption](ctx)
	span.LogAPIAttrs(attribute.String("branch_name", opt.BranchName), attribute.String("source_commit_requested", cmp.Or(opt.OldRefName, opt.OldBranchName))) //nolint:staticcheck // deprecated field

	var oldCommit *git.Commit
	var err error

	if len(opt.OldRefName) > 0 {
		oldCommit, err = ctx.Repo.GitRepo.GetCommit(ctx, opt.OldRefName)
		if err != nil {
			ctx.APIErrorInternal(err)
			return
		}
	} else if len(opt.OldBranchName) > 0 { //nolint:staticcheck // deprecated field
		if exist, _ := git_model.IsBranchExist(ctx, ctx.Repo.Repository.ID, opt.OldBranchName); exist { //nolint:staticcheck // deprecated field
			oldCommit, err = ctx.Repo.GitRepo.GetBranchCommit(ctx, opt.OldBranchName) //nolint:staticcheck // deprecated field
			if err != nil {
				ctx.APIErrorInternal(err)
				return
			}
		} else {
			span.Outcome("refused_source_missing")
			ctx.APIError(http.StatusNotFound, "The old branch does not exist")
			return
		}
	} else {
		oldCommit, err = ctx.Repo.GitRepo.GetBranchCommit(ctx, ctx.Repo.Repository.DefaultBranch)
		if err != nil {
			ctx.APIErrorInternal(err)
			return
		}
	}
	existed, err := git_model.IsBranchExist(ctx, ctx.Repo.Repository.ID, opt.BranchName)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	span.LogAPIAttrs(attribute.String("source_commit_sha", oldCommit.ID.String()), attribute.Bool("branch_existed", existed))

	err = repo_service.CreateNewBranchFromCommit(ctx, ctx.Doer, ctx.Repo.Repository, ctx.Repo.GitRepo, oldCommit.ID.String(), opt.BranchName)
	if err != nil {
		if git_model.IsErrBranchNotExist(err) {
			ctx.APIError(http.StatusNotFound, "The old branch does not exist")
		} else if release_service.IsErrTagAlreadyExists(err) {
			ctx.APIError(http.StatusConflict, "The branch with the same tag already exists.")
		} else if git_model.IsErrBranchAlreadyExists(err) || git.IsErrPushOutOfDate(err) {
			span.Outcome("refused_branch_exists")
			ctx.APIError(http.StatusConflict, "The branch already exists.")
		} else if git_model.IsErrBranchNameConflict(err) {
			ctx.APIError(http.StatusConflict, "The branch with the same name already exists.")
		} else {
			ctx.APIErrorInternal(err)
		}
		return
	}

	commit, err := ctx.Repo.GitRepo.GetBranchCommit(ctx, opt.BranchName)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	span.LogAPIAttrs(attribute.String("branch_commit_sha_after", commit.ID.String()))

	branchProtection, err := git_model.GetFirstMatchProtectedBranchRule(ctx, ctx.Repo.Repository.ID, opt.BranchName)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	br, err := convert.ToBranch(ctx, ctx.Repo.Repository, opt.BranchName, commit, branchProtection, ctx.Doer, ctx.Repo.Permission.IsAdmin())
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	ctx.JSON(http.StatusCreated, br)
}

// ListBranches list all the branches of a repository
func ListBranches(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/branches repository repoListBranches
	// ---
	// summary: List a repository's branches
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repo
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repo
	//   type: string
	//   required: true
	// - name: page
	//   in: query
	//   description: page number of results to return (1-based)
	//   type: integer
	// - name: limit
	//   in: query
	//   description: page size of results
	//   type: integer
	// - name: q
	//   in: query
	//   description: branch name substring to filter by
	//   type: string
	// responses:
	//   "200":
	//     "$ref": "#/responses/BranchList"
	span := utils.StartAPISpan(ctx, "api_repo_list", attribute.String("api_operation", "repo.ListBranches"))
	defer span.End()

	var totalNumOfBranches int64
	var apiBranches []*api.Branch
	otherRepo := 0

	listOptions := utils.GetListOptions(ctx)
	keyword := ctx.FormString("q")
	span.LogAPIAttrs(attribute.Bool("repo_is_empty", ctx.Repo.Repository.IsEmpty))

	if !ctx.Repo.Repository.IsEmpty {
		if ctx.Repo.GitRepo == nil {
			ctx.APIErrorInternal(nil)
			return
		}

		branchOpts := git_model.FindBranchOptions{
			ListOptions:     listOptions,
			RepoID:          ctx.Repo.Repository.ID,
			IsDeletedBranch: optional.Some(false),
			Keyword:         keyword,
		}
		logListPage(ctx, span, branchOpts.ListOptions)
		span.LogAPIAttrs(attribute.Int64("search_keyword_length", int64(len(branchOpts.Keyword))))
		var err error
		totalNumOfBranches, err = db.Count[git_model.Branch](ctx, branchOpts)
		if err != nil {
			ctx.APIErrorInternal(err)
			return
		}
		if totalNumOfBranches == 0 { // sync branches immediately because non-empty repository should have at least 1 branch
			totalNumOfBranches, err = repo_module.SyncRepoBranches(ctx, ctx.Repo.Repository.ID, 0)
			if err != nil {
				ctx.APIErrorInternal(err)
				return
			}
		}

		rules, err := git_model.FindRepoProtectedBranchRules(ctx, ctx.Repo.Repository.ID)
		if err != nil {
			ctx.APIErrorInternal(err)
			return
		}

		branches, err := db.Find[git_model.Branch](ctx, branchOpts)
		if err != nil {
			ctx.APIErrorInternal(err)
			return
		}
		if _, gitBranches, err := ctx.Repo.GitRepo.GetBranchNames(ctx, 0, 1); err != nil {
			span.Fail(err)
		} else {
			span.LogAPIAttrs(attribute.Int64("list_matching_counted", int64(gitBranches)))
		}

		apiBranches = make([]*api.Branch, 0, len(branches))
		for i := range branches {
			if branches[i].RepoID != ctx.Repo.Repository.ID || !strings.Contains(strings.ToLower(branches[i].Name), strings.ToLower(keyword)) {
				otherRepo++
			}
			c, err := ctx.Repo.GitRepo.GetBranchCommit(ctx, branches[i].Name)
			if err != nil {
				// Skip if this branch doesn't exist anymore.
				if git.IsErrNotExist(err) {
					totalNumOfBranches--
					continue
				}
				ctx.APIErrorInternal(err)
				return
			}

			branchProtection := rules.GetFirstMatched(branches[i].Name)
			apiBranch, err := convert.ToBranch(ctx, ctx.Repo.Repository, branches[i].Name, c, branchProtection, ctx.Doer, ctx.Repo.Permission.IsAdmin())
			if err != nil {
				ctx.APIErrorInternal(err)
				return
			}
			apiBranches = append(apiBranches, apiBranch)
		}
	}

	logListResult(span, len(apiBranches), totalNumOfBranches, otherRepo)
	ctx.SetLinkHeader(totalNumOfBranches, listOptions.PageSize)
	ctx.SetTotalCountHeader(totalNumOfBranches)
	ctx.JSON(http.StatusOK, apiBranches)
}

// UpdateBranch moves a branch reference to a new commit.
func UpdateBranch(ctx *context.APIContext) {
	// swagger:operation PUT /repos/{owner}/{repo}/branches/{branch} repository repoUpdateBranch
	// ---
	// summary: Update a branch reference to a new commit
	// consumes:
	// - application/json
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repo
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repo
	//   type: string
	//   required: true
	// - name: branch
	//   in: path
	//   description: name of the branch
	//   type: string
	//   required: true
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/UpdateBranchRepoOption"
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "409":
	//     "$ref": "#/responses/conflict"
	//   "422":
	//     "$ref": "#/responses/validationError"
	span := utils.StartAPISpan(ctx, "api_repo_update_branch")
	defer span.End()

	opt := web.GetForm[*api.UpdateBranchRepoOption](ctx)

	branchName := ctx.PathParam("*")
	repo := ctx.Repo.Repository
	logRepoGitGate(span, repo)
	span.LogAPIAttrs(attribute.String("branch_name", branchName), attribute.Bool("force_requested", opt.Force))

	if repo.IsEmpty {
		span.Outcome("refused_repo_empty")
		ctx.APIError(http.StatusNotFound, "Git Repository is empty.")
		return
	}

	if repo.IsMirror {
		span.Outcome("refused_repo_mirror")
		ctx.APIError(http.StatusForbidden, "Git Repository is a mirror.")
		return
	}

	if id, err := ctx.Repo.GitRepo.ConvertToGitID(ctx, opt.NewCommitID); err == nil {
		span.LogAPIAttrs(attribute.String("commit_id_requested", id.String()))
	}
	if opt.OldCommitID != "" {
		if id, err := ctx.Repo.GitRepo.ConvertToGitID(ctx, opt.OldCommitID); err == nil {
			span.LogAPIAttrs(attribute.String("expected_old_commit_sha", id.String()))
		}
	}
	if before, err := git.GetBranchCommitID(ctx, repo, branchName); err == nil {
		span.LogAPIAttrs(attribute.String("branch_sha_before", before))
	}
	// permission check has been done in api.go
	err := repo_service.UpdateBranch(ctx, repo, ctx.Repo.GitRepo, ctx.Doer, branchName, opt.NewCommitID, opt.OldCommitID, opt.Force)
	if after, errAfter := git.GetBranchCommitID(ctx, repo, branchName); errAfter == nil {
		span.LogAPIAttrs(attribute.String("branch_sha_after", after))
	}
	if err != nil {
		var errPushRejected *git.ErrPushRejected
		switch {
		case git_model.IsErrBranchNotExist(err):
			span.Outcome("refused_branch_missing")
			ctx.APIErrorNotFound()
		case errors.Is(err, util.ErrInvalidArgument):
			ctx.APIError(http.StatusUnprocessableEntity, err.Error())
		case errors.As(err, &errPushRejected):
			ctx.APIError(http.StatusForbidden, errPushRejected.Message)
		default:
			ctx.APIErrorInternal(err)
		}
		return
	}

	ctx.Status(http.StatusNoContent)
}

// RenameBranch renames a repository's branch.
func RenameBranch(ctx *context.APIContext) {
	// swagger:operation PATCH /repos/{owner}/{repo}/branches/{branch} repository repoRenameBranch
	// ---
	// summary: Rename a branch
	// consumes:
	// - application/json
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repo
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repo
	//   type: string
	//   required: true
	// - name: branch
	//   in: path
	//   description: name of the branch
	//   type: string
	//   required: true
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/RenameBranchRepoOption"
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "422":
	//     "$ref": "#/responses/validationError"
	span := utils.StartAPISpan(ctx, "api_repo_rename_branch")
	defer span.End()

	opt := web.GetForm[*api.RenameBranchRepoOption](ctx)

	oldName := ctx.PathParam("*")
	repo := ctx.Repo.Repository
	logRepoGitGate(span, repo)
	span.LogAPIAttrs(attribute.String("branch_from", oldName), attribute.String("branch_to", opt.Name), attribute.String("default_branch_before", repo.DefaultBranch))

	if repo.IsEmpty {
		span.Outcome("refused_repo_empty")
		ctx.APIError(http.StatusNotFound, "Git Repository is empty.")
		return
	}

	if repo.IsMirror {
		span.Outcome("refused_repo_mirror")
		ctx.APIError(http.StatusForbidden, "Git Repository is a mirror.")
		return
	}

	fromExisted, err := git_model.IsBranchExist(ctx, repo.ID, oldName)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	toExisted, err := git_model.IsBranchExist(ctx, repo.ID, opt.Name)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	span.LogAPIAttrs(attribute.Bool("branch_existed", fromExisted), attribute.Bool("branch_to_existed", toExisted))
	defer logRenameBranchAfter(ctx, span, oldName, opt.Name)

	msg, err := repo_service.RenameBranch(ctx, repo, ctx.Doer, oldName, opt.Name)
	if err != nil {
		switch {
		case repo_model.IsErrUserDoesNotHaveAccessToRepo(err):
			ctx.APIError(http.StatusForbidden, "User must be a repo or site admin to rename default or protected branches.")
		case errors.Is(err, git_model.ErrBranchIsProtected):
			ctx.APIError(http.StatusForbidden, "Failed to rename branch due to branch protection rules.")
		default:
			ctx.APIErrorInternal(err)
		}
		return
	}
	if msg == "target_exist" {
		span.Outcome("refused_target_exists")
		ctx.APIError(http.StatusUnprocessableEntity, "Cannot rename a branch using the same name or rename to a branch that already exists.")
		return
	}
	if msg == "from_not_exist" {
		span.Outcome("refused_branch_missing")
		ctx.APIError(http.StatusNotFound, "Branch doesn't exist.")
		return
	}

	ctx.Status(http.StatusNoContent)
}

// GetBranchProtection gets a branch protection
func GetBranchProtection(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/branch_protections/{name} repository repoGetBranchProtection
	// ---
	// summary: Get a specific branch protection for the repository
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repo
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repo
	//   type: string
	//   required: true
	// - name: name
	//   in: path
	//   description: name of protected branch
	//   type: string
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/BranchProtection"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_read", attribute.String("api_operation", "repo.GetBranchProtection"))
	defer span.End()

	repo := ctx.Repo.Repository
	bpName := ctx.PathParam("*")
	bp, err := git_model.GetProtectedBranchRuleByName(ctx, repo.ID, bpName)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	if bp == nil || bp.RepoID != repo.ID {
		ctx.APIErrorNotFound()
		return
	}

	ctx.JSON(http.StatusOK, convert.ToBranchProtection(ctx, bp, repo))
}

// ListBranchProtections list branch protections for a repo
func ListBranchProtections(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/branch_protections repository repoListBranchProtection
	// ---
	// summary: List branch protections for a repository
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repo
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repo
	//   type: string
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/BranchProtectionList"
	span := utils.StartAPISpan(ctx, "api_repo_list", attribute.String("api_operation", "repo.ListBranchProtections"))
	defer span.End()

	repo := ctx.Repo.Repository
	bps, err := git_model.FindRepoProtectedBranchRules(ctx, repo.ID)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	if counted, err := db.GetEngine(ctx).Where("repo_id = ?", repo.ID).Count(new(git_model.ProtectedBranch)); err != nil {
		span.Fail(err)
	} else {
		span.LogAPIAttrs(attribute.Int64("list_matching_counted", counted))
	}
	otherRepo := 0
	apiBps := make([]*api.BranchProtection, len(bps))
	for i := range bps {
		if bps[i].RepoID != repo.ID {
			otherRepo++
		}
		apiBps[i] = convert.ToBranchProtection(ctx, bps[i], repo)
	}
	logListResult(span, len(bps), int64(len(bps)), otherRepo)

	ctx.JSON(http.StatusOK, apiBps)
}

// CreateBranchProtection creates a branch protection for a repo
func CreateBranchProtection(ctx *context.APIContext) {
	// swagger:operation POST /repos/{owner}/{repo}/branch_protections repository repoCreateBranchProtection
	// ---
	// summary: Create a branch protections for a repository
	// consumes:
	// - application/json
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repo
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repo
	//   type: string
	//   required: true
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/CreateBranchProtectionOption"
	// responses:
	//   "201":
	//     "$ref": "#/responses/BranchProtection"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "422":
	//     "$ref": "#/responses/validationError"
	//   "423":
	//     "$ref": "#/responses/repoArchivedError"
	span := utils.StartAPISpan(ctx, "api_repo_create_branch_protection")
	defer span.End()

	form := web.GetForm[*api.CreateBranchProtectionOption](ctx)
	repo := ctx.Repo.Repository

	ruleName := form.RuleName
	if ruleName == "" {
		ruleName = form.BranchName //nolint:staticcheck // deprecated field
	}
	if len(ruleName) == 0 {
		ctx.APIError(http.StatusBadRequest, "both rule_name and branch_name are empty")
		return
	}

	protectBranch, err := git_model.GetProtectedBranchRuleByName(ctx, repo.ID, ruleName)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	} else if protectBranch != nil {
		ctx.APIError(http.StatusForbidden, "Branch protection already exist")
		return
	}

	var requiredApprovals int64
	if form.RequiredApprovals > 0 {
		requiredApprovals = form.RequiredApprovals
	}
	span.LogAPIAttrs(attribute.String("protection_rule_requested", ruleName), attribute.Bool("can_push_requested", form.EnablePush),
		attribute.Int64("required_approvals_requested", form.RequiredApprovals))

	whitelistUsers, err := user_model.GetUserIDsByNames(ctx, form.PushWhitelistUsernames, false)
	if err != nil {
		if user_model.IsErrUserNotExist(err) {
			ctx.APIError(http.StatusUnprocessableEntity, err.Error())
			return
		}
		ctx.APIErrorInternal(err)
		return
	}
	forcePushAllowlistUsers, err := user_model.GetUserIDsByNames(ctx, form.ForcePushAllowlistUsernames, false)
	if err != nil {
		if user_model.IsErrUserNotExist(err) {
			ctx.APIError(http.StatusUnprocessableEntity, err.Error())
			return
		}
		ctx.APIErrorInternal(err)
		return
	}
	mergeWhitelistUsers, err := user_model.GetUserIDsByNames(ctx, form.MergeWhitelistUsernames, false)
	if err != nil {
		if user_model.IsErrUserNotExist(err) {
			ctx.APIError(http.StatusUnprocessableEntity, err.Error())
			return
		}
		ctx.APIErrorInternal(err)
		return
	}
	approvalsWhitelistUsers, err := user_model.GetUserIDsByNames(ctx, form.ApprovalsWhitelistUsernames, false)
	if err != nil {
		if user_model.IsErrUserNotExist(err) {
			ctx.APIError(http.StatusUnprocessableEntity, err.Error())
			return
		}
		ctx.APIErrorInternal(err)
		return
	}
	var bypassAllowlistUsers []int64
	if form.EnableBypassAllowlist {
		bypassAllowlistUsers, err = user_model.GetUserIDsByNames(ctx, form.BypassAllowlistUsernames, false)
		if err != nil {
			if user_model.IsErrUserNotExist(err) {
				ctx.APIError(http.StatusUnprocessableEntity, err.Error())
				return
			}
			ctx.APIErrorInternal(err)
			return
		}
	}
	var whitelistTeams, forcePushAllowlistTeams, mergeWhitelistTeams, approvalsWhitelistTeams, bypassAllowlistTeams []int64
	if repo.Owner.IsOrganization() {
		whitelistTeams, err = organization.GetTeamIDsByNames(ctx, repo.OwnerID, form.PushWhitelistTeams, false)
		if err != nil {
			if organization.IsErrTeamNotExist(err) {
				ctx.APIError(http.StatusUnprocessableEntity, err.Error())
				return
			}
			ctx.APIErrorInternal(err)
			return
		}
		forcePushAllowlistTeams, err = organization.GetTeamIDsByNames(ctx, repo.OwnerID, form.ForcePushAllowlistTeams, false)
		if err != nil {
			if organization.IsErrTeamNotExist(err) {
				ctx.APIError(http.StatusUnprocessableEntity, err.Error())
				return
			}
			ctx.APIErrorInternal(err)
			return
		}
		mergeWhitelistTeams, err = organization.GetTeamIDsByNames(ctx, repo.OwnerID, form.MergeWhitelistTeams, false)
		if err != nil {
			if organization.IsErrTeamNotExist(err) {
				ctx.APIError(http.StatusUnprocessableEntity, err.Error())
				return
			}
			ctx.APIErrorInternal(err)
			return
		}
		approvalsWhitelistTeams, err = organization.GetTeamIDsByNames(ctx, repo.OwnerID, form.ApprovalsWhitelistTeams, false)
		if err != nil {
			if organization.IsErrTeamNotExist(err) {
				ctx.APIError(http.StatusUnprocessableEntity, err.Error())
				return
			}
			ctx.APIErrorInternal(err)
			return
		}
		if form.EnableBypassAllowlist {
			bypassAllowlistTeams, err = organization.GetTeamIDsByNames(ctx, repo.OwnerID, form.BypassAllowlistTeams, false)
			if err != nil {
				if organization.IsErrTeamNotExist(err) {
					ctx.APIError(http.StatusUnprocessableEntity, err.Error())
					return
				}
				ctx.APIErrorInternal(err)
				return
			}
		}
	}

	protectBranch = &git_model.ProtectedBranch{
		RepoID:                        ctx.Repo.Repository.ID,
		RuleName:                      ruleName,
		Priority:                      form.Priority,
		CanPush:                       form.EnablePush,
		EnableWhitelist:               form.EnablePush && form.EnablePushWhitelist,
		WhitelistDeployKeys:           form.EnablePush && form.EnablePushWhitelist && form.PushWhitelistDeployKeys,
		CanForcePush:                  form.EnablePush && form.EnableForcePush,
		EnableForcePushAllowlist:      form.EnablePush && form.EnableForcePush && form.EnableForcePushAllowlist,
		ForcePushAllowlistDeployKeys:  form.EnablePush && form.EnableForcePush && form.EnableForcePushAllowlist && form.ForcePushAllowlistDeployKeys,
		EnableMergeWhitelist:          form.EnableMergeWhitelist,
		EnableBypassAllowlist:         form.EnableBypassAllowlist,
		EnableStatusCheck:             form.EnableStatusCheck,
		StatusCheckContexts:           form.StatusCheckContexts,
		EnableApprovalsWhitelist:      form.EnableApprovalsWhitelist,
		RequiredApprovals:             requiredApprovals,
		BlockOnRejectedReviews:        form.BlockOnRejectedReviews,
		BlockOnOfficialReviewRequests: form.BlockOnOfficialReviewRequests,
		BlockOnCodeownerReviews:       form.BlockOnCodeownerReviews,
		DismissStaleApprovals:         form.DismissStaleApprovals,
		IgnoreStaleApprovals:          form.IgnoreStaleApprovals,
		RequireSignedCommits:          form.RequireSignedCommits,
		ProtectedFilePatterns:         form.ProtectedFilePatterns,
		UnprotectedFilePatterns:       form.UnprotectedFilePatterns,
		BlockOnOutdatedBranch:         form.BlockOnOutdatedBranch,
		BlockAdminMergeOverride:       form.BlockAdminMergeOverride,
	}

	if err := pull_service.CreateOrUpdateProtectedBranch(ctx, ctx.Repo.Repository, protectBranch, git_model.WhitelistOptions{
		UserIDs:          whitelistUsers,
		TeamIDs:          whitelistTeams,
		ForcePushUserIDs: forcePushAllowlistUsers,
		ForcePushTeamIDs: forcePushAllowlistTeams,
		MergeUserIDs:     mergeWhitelistUsers,
		MergeTeamIDs:     mergeWhitelistTeams,
		ApprovalsUserIDs: approvalsWhitelistUsers,
		ApprovalsTeamIDs: approvalsWhitelistTeams,
		BypassUserIDs:    bypassAllowlistUsers,
		BypassTeamIDs:    bypassAllowlistTeams,
	}); err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	audit.Record(ctx, audit_model.RepositoryBranchProtectionAdd, ctx.Repo.Repository, "rule", protectBranch.RuleName)

	// Reload from db to get all whitelists
	bp, err := git_model.GetProtectedBranchRuleByName(ctx, ctx.Repo.Repository.ID, ruleName)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	if bp == nil || bp.RepoID != ctx.Repo.Repository.ID {
		ctx.APIErrorInternal(err)
		return
	}
	logProtectionAfter(span, bp)

	ctx.JSON(http.StatusCreated, convert.ToBranchProtection(ctx, bp, repo))
}

// EditBranchProtection edits a branch protection for a repo
func EditBranchProtection(ctx *context.APIContext) {
	// swagger:operation PATCH /repos/{owner}/{repo}/branch_protections/{name} repository repoEditBranchProtection
	// ---
	// summary: Edit a branch protections for a repository. Only fields that are set will be changed
	// consumes:
	// - application/json
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repo
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repo
	//   type: string
	//   required: true
	// - name: name
	//   in: path
	//   description: name of protected branch
	//   type: string
	//   required: true
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/EditBranchProtectionOption"
	// responses:
	//   "200":
	//     "$ref": "#/responses/BranchProtection"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "422":
	//     "$ref": "#/responses/validationError"
	//   "423":
	//     "$ref": "#/responses/repoArchivedError"
	span := utils.StartAPISpan(ctx, "api_repo_edit_branch_protection")
	defer span.End()

	form := web.GetForm[*api.EditBranchProtectionOption](ctx)
	repo := ctx.Repo.Repository
	bpName := ctx.PathParam("*")
	protectBranch, err := git_model.GetProtectedBranchRuleByName(ctx, repo.ID, bpName)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	if protectBranch == nil || protectBranch.RepoID != repo.ID {
		ctx.APIErrorNotFound()
		return
	}

	span.LogAPIAttrs(attribute.String("protection_rule_requested", bpName), attribute.Bool("can_push_before", protectBranch.CanPush),
		attribute.Int64("required_approvals_before", protectBranch.RequiredApprovals))
	if form.EnablePush != nil {
		span.LogAPIAttrs(attribute.Bool("can_push_requested", *form.EnablePush))
	}
	if form.RequiredApprovals != nil {
		span.LogAPIAttrs(attribute.Int64("required_approvals_requested", *form.RequiredApprovals))
	}
	if form.EnablePush != nil {
		if !*form.EnablePush {
			protectBranch.CanPush = false
			protectBranch.EnableWhitelist = false
			protectBranch.WhitelistDeployKeys = false
		} else {
			protectBranch.CanPush = true
			if form.EnablePushWhitelist != nil {
				if !*form.EnablePushWhitelist {
					protectBranch.EnableWhitelist = false
					protectBranch.WhitelistDeployKeys = false
				} else {
					protectBranch.EnableWhitelist = true
					if form.PushWhitelistDeployKeys != nil {
						protectBranch.WhitelistDeployKeys = *form.PushWhitelistDeployKeys
					}
				}
			}
		}
	}

	if form.EnableForcePush != nil {
		if !*form.EnableForcePush {
			protectBranch.CanForcePush = false
			protectBranch.EnableForcePushAllowlist = false
			protectBranch.ForcePushAllowlistDeployKeys = false
		} else {
			protectBranch.CanForcePush = true
			if form.EnableForcePushAllowlist != nil {
				if !*form.EnableForcePushAllowlist {
					protectBranch.EnableForcePushAllowlist = false
					protectBranch.ForcePushAllowlistDeployKeys = false
				} else {
					protectBranch.EnableForcePushAllowlist = true
					if form.ForcePushAllowlistDeployKeys != nil {
						protectBranch.ForcePushAllowlistDeployKeys = *form.ForcePushAllowlistDeployKeys
					}
				}
			}
		}
	}

	if form.Priority != nil {
		protectBranch.Priority = *form.Priority
	}

	if form.EnableMergeWhitelist != nil {
		protectBranch.EnableMergeWhitelist = *form.EnableMergeWhitelist
	}

	if form.EnableBypassAllowlist != nil {
		protectBranch.EnableBypassAllowlist = *form.EnableBypassAllowlist
	}

	if form.EnableStatusCheck != nil {
		protectBranch.EnableStatusCheck = *form.EnableStatusCheck
	}

	if form.StatusCheckContexts != nil {
		protectBranch.StatusCheckContexts = form.StatusCheckContexts
	}

	if form.RequiredApprovals != nil && *form.RequiredApprovals >= 0 {
		protectBranch.RequiredApprovals = *form.RequiredApprovals
	}

	if form.EnableApprovalsWhitelist != nil {
		protectBranch.EnableApprovalsWhitelist = *form.EnableApprovalsWhitelist
	}

	if form.BlockOnRejectedReviews != nil {
		protectBranch.BlockOnRejectedReviews = *form.BlockOnRejectedReviews
	}

	if form.BlockOnOfficialReviewRequests != nil {
		protectBranch.BlockOnOfficialReviewRequests = *form.BlockOnOfficialReviewRequests
	}

	if form.BlockOnCodeownerReviews != nil {
		protectBranch.BlockOnCodeownerReviews = *form.BlockOnCodeownerReviews
	}

	if form.DismissStaleApprovals != nil {
		protectBranch.DismissStaleApprovals = *form.DismissStaleApprovals
	}

	if form.IgnoreStaleApprovals != nil {
		protectBranch.IgnoreStaleApprovals = *form.IgnoreStaleApprovals
	}

	if form.RequireSignedCommits != nil {
		protectBranch.RequireSignedCommits = *form.RequireSignedCommits
	}

	if form.ProtectedFilePatterns != nil {
		protectBranch.ProtectedFilePatterns = *form.ProtectedFilePatterns
	}

	if form.UnprotectedFilePatterns != nil {
		protectBranch.UnprotectedFilePatterns = *form.UnprotectedFilePatterns
	}

	if form.BlockOnOutdatedBranch != nil {
		protectBranch.BlockOnOutdatedBranch = *form.BlockOnOutdatedBranch
	}

	if form.BlockAdminMergeOverride != nil {
		protectBranch.BlockAdminMergeOverride = *form.BlockAdminMergeOverride
	}

	var whitelistUsers, forcePushAllowlistUsers, mergeWhitelistUsers, approvalsWhitelistUsers, bypassAllowlistUsers []int64
	if form.PushWhitelistUsernames != nil {
		whitelistUsers, err = user_model.GetUserIDsByNames(ctx, form.PushWhitelistUsernames, false)
		if err != nil {
			if user_model.IsErrUserNotExist(err) {
				ctx.APIError(http.StatusUnprocessableEntity, err.Error())
				return
			}
			ctx.APIErrorInternal(err)
			return
		}
	} else {
		whitelistUsers = protectBranch.WhitelistUserIDs
	}
	if form.ForcePushAllowlistUsernames != nil {
		forcePushAllowlistUsers, err = user_model.GetUserIDsByNames(ctx, form.ForcePushAllowlistUsernames, false)
		if err != nil {
			if user_model.IsErrUserNotExist(err) {
				ctx.APIError(http.StatusUnprocessableEntity, err.Error())
				return
			}
			ctx.APIErrorInternal(err)
			return
		}
	} else {
		forcePushAllowlistUsers = protectBranch.ForcePushAllowlistUserIDs
	}
	if form.MergeWhitelistUsernames != nil {
		mergeWhitelistUsers, err = user_model.GetUserIDsByNames(ctx, form.MergeWhitelistUsernames, false)
		if err != nil {
			if user_model.IsErrUserNotExist(err) {
				ctx.APIError(http.StatusUnprocessableEntity, err.Error())
				return
			}
			ctx.APIErrorInternal(err)
			return
		}
	} else {
		mergeWhitelistUsers = protectBranch.MergeWhitelistUserIDs
	}
	if form.ApprovalsWhitelistUsernames != nil {
		approvalsWhitelistUsers, err = user_model.GetUserIDsByNames(ctx, form.ApprovalsWhitelistUsernames, false)
		if err != nil {
			if user_model.IsErrUserNotExist(err) {
				ctx.APIError(http.StatusUnprocessableEntity, err.Error())
				return
			}
			ctx.APIErrorInternal(err)
			return
		}
	} else {
		approvalsWhitelistUsers = protectBranch.ApprovalsWhitelistUserIDs
	}
	if form.BypassAllowlistUsernames != nil {
		bypassAllowlistUsers, err = user_model.GetUserIDsByNames(ctx, form.BypassAllowlistUsernames, false)
		if err != nil {
			if user_model.IsErrUserNotExist(err) {
				ctx.APIError(http.StatusUnprocessableEntity, err.Error())
				return
			}
			ctx.APIErrorInternal(err)
			return
		}
	} else {
		bypassAllowlistUsers = protectBranch.BypassAllowlistUserIDs
	}

	var whitelistTeams, forcePushAllowlistTeams, mergeWhitelistTeams, approvalsWhitelistTeams, bypassAllowlistTeams []int64
	if repo.Owner.IsOrganization() {
		if form.PushWhitelistTeams != nil {
			whitelistTeams, err = organization.GetTeamIDsByNames(ctx, repo.OwnerID, form.PushWhitelistTeams, false)
			if err != nil {
				if organization.IsErrTeamNotExist(err) {
					ctx.APIError(http.StatusUnprocessableEntity, err.Error())
					return
				}
				ctx.APIErrorInternal(err)
				return
			}
		} else {
			whitelistTeams = protectBranch.WhitelistTeamIDs
		}
		if form.ForcePushAllowlistTeams != nil {
			forcePushAllowlistTeams, err = organization.GetTeamIDsByNames(ctx, repo.OwnerID, form.ForcePushAllowlistTeams, false)
			if err != nil {
				if organization.IsErrTeamNotExist(err) {
					ctx.APIError(http.StatusUnprocessableEntity, err.Error())
					return
				}
				ctx.APIErrorInternal(err)
				return
			}
		} else {
			forcePushAllowlistTeams = protectBranch.ForcePushAllowlistTeamIDs
		}
		if form.MergeWhitelistTeams != nil {
			mergeWhitelistTeams, err = organization.GetTeamIDsByNames(ctx, repo.OwnerID, form.MergeWhitelistTeams, false)
			if err != nil {
				if organization.IsErrTeamNotExist(err) {
					ctx.APIError(http.StatusUnprocessableEntity, err.Error())
					return
				}
				ctx.APIErrorInternal(err)
				return
			}
		} else {
			mergeWhitelistTeams = protectBranch.MergeWhitelistTeamIDs
		}
		if form.ApprovalsWhitelistTeams != nil {
			approvalsWhitelistTeams, err = organization.GetTeamIDsByNames(ctx, repo.OwnerID, form.ApprovalsWhitelistTeams, false)
			if err != nil {
				if organization.IsErrTeamNotExist(err) {
					ctx.APIError(http.StatusUnprocessableEntity, err.Error())
					return
				}
				ctx.APIErrorInternal(err)
				return
			}
		} else {
			approvalsWhitelistTeams = protectBranch.ApprovalsWhitelistTeamIDs
		}
		if form.BypassAllowlistTeams != nil {
			bypassAllowlistTeams, err = organization.GetTeamIDsByNames(ctx, repo.OwnerID, form.BypassAllowlistTeams, false)
			if err != nil {
				if organization.IsErrTeamNotExist(err) {
					ctx.APIError(http.StatusUnprocessableEntity, err.Error())
					return
				}
				ctx.APIErrorInternal(err)
				return
			}
		} else {
			bypassAllowlistTeams = protectBranch.BypassAllowlistTeamIDs
		}
	}
	if !protectBranch.EnableBypassAllowlist {
		bypassAllowlistUsers = nil
		bypassAllowlistTeams = nil
	}

	err = git_model.UpdateProtectBranch(ctx, ctx.Repo.Repository, protectBranch, git_model.WhitelistOptions{
		UserIDs:          whitelistUsers,
		TeamIDs:          whitelistTeams,
		ForcePushUserIDs: forcePushAllowlistUsers,
		ForcePushTeamIDs: forcePushAllowlistTeams,
		MergeUserIDs:     mergeWhitelistUsers,
		MergeTeamIDs:     mergeWhitelistTeams,
		ApprovalsUserIDs: approvalsWhitelistUsers,
		ApprovalsTeamIDs: approvalsWhitelistTeams,
		BypassUserIDs:    bypassAllowlistUsers,
		BypassTeamIDs:    bypassAllowlistTeams,
	})
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	audit.Record(ctx, audit_model.RepositoryBranchProtectionUpdate, ctx.Repo.Repository, "rule", protectBranch.RuleName)

	isPlainRule := !git_model.IsRuleNameSpecial(bpName)
	var isBranchExist bool
	if isPlainRule {
		isBranchExist, err = git_model.IsBranchExist(ctx, ctx.Repo.Repository.ID, bpName)
		if err != nil {
			ctx.APIErrorInternal(err)
			return
		}
	}

	if isBranchExist {
		if err = pull_service.CheckPRsForBaseBranch(ctx, ctx.Repo.Repository, bpName); err != nil {
			ctx.APIErrorInternal(err)
			return
		}
	} else {
		if !isPlainRule {
			if ctx.Repo.GitRepo == nil {
				ctx.Repo.GitRepo, err = git.RepositoryFromRequestContextOrOpen(ctx, ctx.Repo.Repository)
				if err != nil {
					ctx.APIErrorInternal(err)
					return
				}
			}

			// FIXME: since we only need to recheck files protected rules, we could improve this
			matchedBranches, err := git_model.FindAllMatchedBranches(ctx, ctx.Repo.Repository.ID, protectBranch.RuleName)
			if err != nil {
				ctx.APIErrorInternal(err)
				return
			}

			for _, branchName := range matchedBranches {
				if err = pull_service.CheckPRsForBaseBranch(ctx, ctx.Repo.Repository, branchName); err != nil {
					ctx.APIErrorInternal(err)
					return
				}
			}
		}
	}

	// Reload from db to ensure get all whitelists
	bp, err := git_model.GetProtectedBranchRuleByName(ctx, repo.ID, bpName)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	if bp == nil || bp.RepoID != ctx.Repo.Repository.ID {
		ctx.APIErrorInternal(err)
		return
	}
	logProtectionAfter(span, bp)

	ctx.JSON(http.StatusOK, convert.ToBranchProtection(ctx, bp, repo))
}

// DeleteBranchProtection deletes a branch protection for a repo
func DeleteBranchProtection(ctx *context.APIContext) {
	// swagger:operation DELETE /repos/{owner}/{repo}/branch_protections/{name} repository repoDeleteBranchProtection
	// ---
	// summary: Delete a specific branch protection for the repository
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repo
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repo
	//   type: string
	//   required: true
	// - name: name
	//   in: path
	//   description: name of protected branch
	//   type: string
	//   required: true
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_repo_delete_branch_protection")
	defer span.End()

	repo := ctx.Repo.Repository
	bpName := ctx.PathParam("*")
	bp, err := git_model.GetProtectedBranchRuleByName(ctx, repo.ID, bpName)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	if bp == nil || bp.RepoID != repo.ID {
		ctx.APIErrorNotFound()
		return
	}

	if err := git_model.DeleteProtectedBranch(ctx, ctx.Repo.Repository, bp.ID); err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	left, err := git_model.GetProtectedBranchRuleByName(ctx, repo.ID, bpName)
	if err != nil {
		span.Fail(err)
	}
	span.LogAPIAttrs(attribute.Bool("protection_exists_after", left != nil))
	audit.Record(ctx, audit_model.RepositoryBranchProtectionRemove, ctx.Repo.Repository, "rule", bp.RuleName)

	ctx.Status(http.StatusNoContent)
}

// UpdateBranchProtectionPriories updates the priorities of branch protections for a repo
func UpdateBranchProtectionPriories(ctx *context.APIContext) {
	// swagger:operation POST /repos/{owner}/{repo}/branch_protections/priority repository repoUpdateBranchProtectionPriories
	// ---
	// summary: Update the priorities of branch protections for a repository.
	// consumes:
	// - application/json
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repo
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repo
	//   type: string
	//   required: true
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/UpdateBranchProtectionPriories"
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "422":
	//     "$ref": "#/responses/validationError"
	//   "423":
	//     "$ref": "#/responses/repoArchivedError"
	span := utils.StartAPISpan(ctx, "api_repo_update_branch_protection_priories")
	defer span.End()

	form := web.GetForm[*api.UpdateBranchProtectionPriories](ctx)
	repo := ctx.Repo.Repository

	span.LogAPIAttrs(attribute.String("protection_ids_requested", joinIDs(form.IDs)))
	if err := git_model.UpdateProtectBranchPriorities(ctx, repo, form.IDs); err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	logProtectionOrderAfter(ctx, span, form.IDs)

	ctx.Status(http.StatusNoContent)
}

func MergeUpstream(ctx *context.APIContext) {
	// swagger:operation POST /repos/{owner}/{repo}/merge-upstream repository repoMergeUpstream
	// ---
	// summary: Merge a branch from upstream
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repo
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repo
	//   type: string
	//   required: true
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/MergeUpstreamRequest"
	// responses:
	//   "200":
	//     "$ref": "#/responses/MergeUpstreamResponse"
	//   "400":
	//     "$ref": "#/responses/error"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "409":
	//     "$ref": "#/responses/error"
	span := utils.StartAPISpan(ctx, "api_repo_merge_upstream")
	defer span.End()

	form := web.GetForm[*api.MergeUpstreamRequest](ctx)
	span.LogAPIAttrs(attribute.String("branch_name", form.Branch), attribute.Bool("ff_only", form.FfOnly), attribute.Bool("repo_is_fork", ctx.Repo.Repository.IsFork))
	if before, err := git.GetBranchCommitID(ctx, ctx.Repo.Repository, form.Branch); err == nil {
		span.LogAPIAttrs(attribute.String("branch_sha_before", before))
	}
	mergeStyle, err := repo_service.MergeUpstream(ctx, ctx.Doer, ctx.Repo.Repository, form.Branch, form.FfOnly)
	if after, errAfter := git.GetBranchCommitID(ctx, ctx.Repo.Repository, form.Branch); errAfter == nil {
		span.LogAPIAttrs(attribute.String("branch_sha_after", after))
	}
	span.LogAPIAttrs(attribute.String("merge_upstream_style", mergeStyle))
	if err != nil {
		if errors.Is(err, util.ErrInvalidArgument) {
			ctx.APIError(http.StatusBadRequest, err.Error())
			return
		} else if errors.Is(err, util.ErrNotExist) {
			ctx.APIError(http.StatusNotFound, err.Error())
			return
		} else if errors.Is(err, util.ErrPermissionDenied) {
			ctx.APIError(http.StatusForbidden, err.Error())
			return
		} else if pull_service.IsErrMergeConflicts(err) || pull_service.IsErrMergeUnrelatedHistories(err) {
			ctx.APIError(http.StatusConflict, err.Error())
			return
		}
		ctx.APIErrorInternal(err)
		return
	}
	ctx.JSON(http.StatusOK, &api.MergeUpstreamResponse{MergeStyle: mergeStyle})
}

// logProtectionAfter logs the protection rule as stored after the write.
func logProtectionAfter(span *utils.APISpan, bp *git_model.ProtectedBranch) {
	span.LogAPIAttrs(attribute.String("protection_rule_after", bp.RuleName), attribute.Int64("protection_repo_id_after", bp.RepoID),
		attribute.Bool("can_push_after", bp.CanPush), attribute.Int64("required_approvals_after", bp.RequiredApprovals))
}

// logRenameBranchAfter counts both names' active branches and reads the default branch back after a rename.
func logRenameBranchAfter(ctx *context.APIContext, span *utils.APISpan, from, to string) {
	fromAfter, err := git_model.IsBranchExist(ctx, ctx.Repo.Repository.ID, from)
	if err != nil {
		span.Fail(err)
		return
	}
	toAfter, err := git_model.IsBranchExist(ctx, ctx.Repo.Repository.ID, to)
	if err != nil {
		span.Fail(err)
		return
	}
	repo, err := repo_model.GetRepositoryByID(ctx, ctx.Repo.Repository.ID)
	if err != nil {
		span.Fail(err)
		return
	}
	span.LogAPIAttrs(attribute.Int64("branch_from_active_after", util.Iif[int64](fromAfter, 1, 0)), attribute.Int64("branch_to_active_after", util.Iif[int64](toAfter, 1, 0)),
		attribute.String("default_branch_after", repo.DefaultBranch))
}

// logProtectionOrderAfter reads the requested rules back from the database: of those in this repository, the ids in stored priority order.
func logProtectionOrderAfter(ctx *context.APIContext, span *utils.APISpan, requested []int64) {
	rules, err := git_model.FindRepoProtectedBranchRules(ctx, ctx.Repo.Repository.ID)
	if err != nil {
		span.Fail(err)
		return
	}
	priority := make(map[int64]int64, len(rules))
	for _, r := range rules {
		priority[r.ID] = r.Priority
	}
	inRepo := make([]int64, 0, len(requested))
	for _, id := range requested {
		if _, ok := priority[id]; ok {
			inRepo = append(inRepo, id)
		}
	}
	stored := slices.Clone(inRepo)
	slices.SortStableFunc(stored, func(a, b int64) int { return cmp.Compare(priority[a], priority[b]) })
	span.LogAPIAttrs(attribute.String("protection_ids_in_repo", joinIDs(inRepo)), attribute.String("protection_order_after", joinIDs(stored)))
}
