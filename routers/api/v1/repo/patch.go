// Copyright 2021 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"net/http"

	"gitea.dev/modules/git"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/util"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/context"
	"gitea.dev/services/repository/files"

	"go.opentelemetry.io/otel/attribute"
)

// ApplyDiffPatch handles API call for applying a patch
func ApplyDiffPatch(ctx *context.APIContext) {
	// swagger:operation POST /repos/{owner}/{repo}/diffpatch repository repoApplyDiffPatch
	// ---
	// summary: Apply diff patch to repository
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
	//   required: true
	//   schema:
	//     "$ref": "#/definitions/ApplyDiffPatchFileOptions"
	// responses:
	//   "200":
	//     "$ref": "#/responses/FileResponse"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "423":
	//     "$ref": "#/responses/repoArchivedError"
	span := utils.StartAPISpan(ctx, "api_repo_apply_diff_patch")
	defer span.End()

	apiOpts, changeRepoFileOpts := getAPIChangeRepoFileOptions[*api.ApplyDiffPatchFileOptions](ctx)
	opts := &files.ApplyDiffPatchOptions{
		Content: apiOpts.Content,
		Message: util.IfZero(apiOpts.Message, "apply-patch"),

		OldBranch: changeRepoFileOpts.OldBranch,
		NewBranch: changeRepoFileOpts.NewBranch,
		Committer: changeRepoFileOpts.Committer,
		Author:    changeRepoFileOpts.Author,
		Dates:     changeRepoFileOpts.Dates,
		Signoff:   changeRepoFileOpts.Signoff,
	}

	oldBranch := util.IfZero(opts.OldBranch, ctx.Repo.Repository.DefaultBranch)
	newBranch := util.IfZero(opts.NewBranch, oldBranch)
	span.LogAPIAttrs(attribute.Int("content_length", len(apiOpts.Content)), attribute.String("old_branch", oldBranch),
		attribute.String("new_branch", newBranch))

	fileResponse, err := files.ApplyDiffPatch(ctx, ctx.Repo.Repository, ctx.Doer, opts)
	if err != nil {
		handleChangeRepoFilesError(ctx, err)
	} else {
		if fileResponse.Commit != nil {
			span.LogAPIAttrs(attribute.String("commit_sha_created", fileResponse.Commit.SHA))
		}
		if sha, err := git.GetBranchCommitID(ctx, ctx.Repo.Repository, newBranch); err == nil {
			span.LogAPIAttrs(attribute.String("branch_commit_sha_after", sha))
		} else {
			span.Fail(err)
		}
		ctx.JSON(http.StatusCreated, fileResponse)
	}
}
