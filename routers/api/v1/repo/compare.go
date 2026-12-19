// Copyright 2024 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"cmp"
	"net/http"

	user_model "gitea.dev/models/user"
	"gitea.dev/modules/git"
	api "gitea.dev/modules/structs"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/context"
	"gitea.dev/services/convert"
	git_service "gitea.dev/services/git"

	"go.opentelemetry.io/otel/attribute"
)

// CompareDiff compare two branches or commits
func CompareDiff(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/compare/{basehead} repository repoCompareDiff
	// ---
	// summary: Get commit comparison information
	// description: |
	//   By default returns JSON commit comparison information. The raw diff or patch can be
	//   requested with the `output` query parameter set to `diff` or `patch` respectively.
	// produces:
	// - application/json
	// - text/plain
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
	// - name: basehead
	//   in: path
	//   description: compare two refs as `base...head` (or `base..head`); refs may be branches, tags, full or short SHAs (including branch names that contain slashes), optionally with a `^` or `~N` revision suffix.
	//   type: string
	//   required: true
	// - name: output
	//   in: query
	//   description: return the raw comparison as `diff` or `patch` instead of JSON
	//   type: string
	//   enum:
	//   - diff
	//   - patch
	// - name: verification
	//   in: query
	//   description: include verification for every commit (disable for speedup, default 'true')
	//   type: boolean
	// - name: files
	//   in: query
	//   description: include a list of affected files for every commit (disable for speedup, default 'true')
	//   type: boolean
	// responses:
	//   "200":
	//     "$ref": "#/responses/Compare"
	//   "400":
	//     "$ref": "#/responses/error"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_repo_compare")
	defer span.End()

	if ctx.Repo.GitRepo == nil {
		var err error
		ctx.Repo.GitRepo, err = git.RepositoryFromRequestContextOrOpen(ctx, ctx.Repo.Repository)
		if err != nil {
			ctx.APIErrorInternal(err)
			return
		}
	}

	compareInfo, closer := parseCompareInfoLogged(ctx, ctx.PathParam("*"), span)
	if ctx.Written() {
		return
	}
	defer closer()
	logCompareResolved(ctx, span, compareInfo)

	// ?output=diff|patch returns the raw output, otherwise the JSON comparison is returned.
	output := cmp.Or(ctx.FormString("output"), "json")
	span.LogAPIAttrs(attribute.String("compare_output", output))
	switch output {
	case "diff":
		downloadCompareDiffOrPatch(ctx, compareInfo, false)
		return
	case "patch":
		downloadCompareDiffOrPatch(ctx, compareInfo, true)
		return
	}

	verification := ctx.FormString("verification") == "" || ctx.FormBool("verification")
	files := ctx.FormString("files") == "" || ctx.FormBool("files")

	apiCommits := make([]*api.Commit, 0, len(compareInfo.Commits))
	userCache := make(map[string]*user_model.User)

	for i := 0; i < len(compareInfo.Commits); i++ {
		apiCommit, err := convert.ToCommit(
			ctx,
			compareInfo.HeadRepo,
			compareInfo.HeadGitRepo,
			compareInfo.Commits[i],
			userCache,
			convert.ToCommitOptions{
				Stat:         true,
				Verification: verification,
				Files:        files,
			},
		)
		if err != nil {
			ctx.APIErrorInternal(err)
			return
		}
		apiCommits = append(apiCommits, apiCommit)
	}

	span.LogAPIAttrs(attribute.Int("compare_commits_returned", len(apiCommits)))
	ctx.JSON(http.StatusOK, &api.Compare{
		TotalCommits: len(compareInfo.Commits),
		Commits:      apiCommits,
	})
}

// downloadCompareDiffOrPatch writes a comparison's raw diff or patch to the response.
func downloadCompareDiffOrPatch(ctx *context.APIContext, compareInfo *git_service.CompareInfo, patch bool) {
	ctx.Resp.Header().Set("Content-Type", "text/plain; charset=utf-8")
	compareArg := compareInfo.BaseCommitID + compareInfo.CompareSeparator + compareInfo.HeadCommitID

	var err error
	if patch {
		err = compareInfo.HeadGitRepo.GetPatch(ctx, compareArg, ctx.Resp)
	} else {
		err = compareInfo.HeadGitRepo.GetDiff(ctx, compareArg, ctx.Resp)
	}
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
}

// logCompareResolved logs what the comparison used beside each side's commit re-read from git, apart from the resolution under judgement.
func logCompareResolved(ctx *context.APIContext, span *utils.APISpan, ci *git_service.CompareInfo) {
	span.LogAPIAttrs(attribute.String("base_commit_sha", ci.BaseCommitID), attribute.String("head_commit_sha", ci.HeadCommitID),
		attribute.String("compare_base_sha", ci.CompareBase), attribute.Bool("compare_direct", ci.CompareSeparator == ".."),
		attribute.Int("compare_commits", len(ci.Commits)))
	if c, err := ctx.Repo.GitRepo.GetCommit(ctx, ci.BaseRef.String()); err == nil {
		span.LogAPIAttrs(attribute.String("compare_base_sha_reread", c.ID.String()))
	}
	if c, err := ci.HeadGitRepo.GetCommit(ctx, ci.HeadRef.String()); err == nil {
		span.LogAPIAttrs(attribute.String("compare_head_sha_reread", c.ID.String()))
	}
}
