// Copyright 2024 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"errors"
	"net/http"

	repo_model "gitea.dev/models/repo"
	"gitea.dev/modules/util"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/context"
	archiver_service "gitea.dev/services/repository/archiver"

	"go.opentelemetry.io/otel/attribute"
)

func serveRepoArchive(ctx *context.APIContext, reqFileName string, paths []string) {
	refName, archiveType := repo_model.SplitArchiveNameType(reqFileName)
	utils.LogCurrentAPIAttrs(ctx, attribute.String("archive_type", archiveType.String()), attribute.Int("archive_paths_requested", len(paths)),
		attribute.Int64("ref_input_length", int64(len(refName))))
	aReq, err := archiver_service.NewRequest(ctx, ctx.Repo.Repository, ctx.Repo.GitRepo, reqFileName, paths)
	if aReq != nil {
		utils.LogCurrentAPIAttrs(ctx, attribute.String("commit_sha", aReq.CommitID))
	}
	if err != nil {
		if errors.Is(err, util.ErrInvalidArgument) {
			ctx.APIError(http.StatusBadRequest, err.Error())
		} else if errors.Is(err, util.ErrNotExist) {
			ctx.APIError(http.StatusNotFound, err.Error())
		} else {
			ctx.APIErrorInternal(err)
		}
		return
	}
	err = archiver_service.ServeRepoArchive(ctx.Base, aReq)
	if err != nil {
		if errors.Is(err, util.ErrInvalidArgument) {
			ctx.APIError(http.StatusBadRequest, err.Error())
		} else {
			ctx.APIErrorInternal(err)
		}
	}
}

// DownloadArchive is the GitHub-compatible endpoint to download repository archives
// TODO: The API document is missing: Add github compatible tarball download API endpoints (#32572)
func DownloadArchive(ctx *context.APIContext) {
	span := utils.StartAPISpan(ctx, "api_repo_archive_download", attribute.String("api_operation", "repo.DownloadArchive"))
	defer span.End()

	var tp repo_model.ArchiveType
	switch ballType := ctx.PathParam("ball_type"); ballType {
	case "tarball":
		tp = repo_model.ArchiveTarGz
	case "zipball":
		tp = repo_model.ArchiveZip
	case "bundle":
		tp = repo_model.ArchiveBundle
	default:
		ctx.APIError(http.StatusBadRequest, "Unknown archive type: "+ballType)
		return
	}
	serveRepoArchive(ctx, ctx.PathParam("*")+"."+tp.String(), ctx.FormStrings("path"))
}
