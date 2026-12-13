// Copyright 2021 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"net/http"
	"strings"

	"gitea.dev/modules/util"
	"gitea.dev/services/context"
	"gitea.dev/services/forms"
	"gitea.dev/services/repository/files"

	"go.opentelemetry.io/otel/attribute"
)

func NewDiffPatch(ctx *context.Context) {
	prepareEditorPage(ctx, "_diffpatch")
	if ctx.Written() {
		return
	}

	ctx.Data["PageIsPatch"] = true
	ctx.Data["CodeEditorConfig"] = CodeEditorConfig{Filename: "diff.patch"}
	ctx.HTML(http.StatusOK, tplPatchFile)
}

// NewDiffPatchPost response for sending patch page
func NewDiffPatchPost(ctx *context.Context) {
	u := BeginUnit(ctx, "repo_file_commit", attribute.Int64("repo_id", RepoID(ctx)), attribute.Int64("user_id", DoerID(ctx)))
	defer u.End()
	parsed := prepareEditorCommitSubmittedForm[*forms.EditRepoFileForm](ctx, u)
	if ctx.Written() {
		return
	}

	u.Set(attribute.String("file_commit_operation", "apply_patch"))
	defaultCommitMessage := ctx.Locale.TrString("repo.editor.patch")
	_, err := files.ApplyDiffPatch(ctx, ctx.Repo.Repository, ctx.Doer, &files.ApplyDiffPatchOptions{
		LastCommitID: parsed.form.LastCommit,
		OldBranch:    parsed.OldBranchName,
		NewBranch:    parsed.NewBranchName,
		Message:      parsed.GetCommitMessage(defaultCommitMessage),
		Content:      strings.ReplaceAll(parsed.form.Content.Value(), "\r\n", "\n"),
		Author:       parsed.GitCommitter,
		Committer:    parsed.GitCommitter,
	})
	if err != nil {
		err = util.ErrorWrapTranslatable(err, "repo.editor.fail_to_apply_patch")
	}
	if err != nil {
		editorHandleFileOperationError(ctx, u, parsed.NewBranchName, err)
		return
	}
	u.Outcome("committed")
	u.Set(attribute.Bool("file_commit_branch_exists_after", ctx.Repo.GitRepo.IsBranchExist(ctx, parsed.NewBranchName)))
	redirectForCommitChoice(ctx, parsed, parsed.form.TreePath)
}
