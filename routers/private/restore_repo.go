// Copyright 2021 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package private

import (
	"io"
	"net/http"

	repo_model "gitea.dev/models/repo"
	"gitea.dev/modules/json"
	myCtx "gitea.dev/services/context"
	"gitea.dev/services/migrations"

	"go.opentelemetry.io/otel/attribute"
)

// RestoreRepo restore a repository from data
func RestoreRepo(ctx *myCtx.PrivateContext) {
	op := startPrivateOp(ctx, "private_restore_repo")
	defer op.end()
	bs, err := io.ReadAll(ctx.Req.Body)
	if err != nil {
		op.failPrivatef("%v", err)
		return
	}
	params := struct {
		RepoDir    string
		OwnerName  string
		RepoName   string
		Units      []string
		Validation bool
	}{}
	if err = json.Unmarshal(bs, &params); err != nil {
		op.refusePrivateAs500("refused_invalid_request", err.Error())
		return
	}
	op.setPrivateAttrs(attribute.StringSlice("restore_units", params.Units), attribute.Bool("restore_validation", params.Validation),
		attribute.String("repo_name_requested", params.RepoName), attribute.Int("restore_owner_name_length", len(params.OwnerName)))

	if err := migrations.RestoreRepository(
		ctx,
		params.RepoDir,
		params.OwnerName,
		params.RepoName,
		params.Units,
		params.Validation,
	); err != nil {
		op.failPrivatef("%v", err)
	} else {
		if repo, err := repo_model.GetRepositoryByOwnerAndName(ctx, params.OwnerName, params.RepoName); err == nil {
			op.setPrivateAttrs(attribute.Int64("repo_id", repo.ID), attribute.String("repo_name_found", repo.LowerName))
		} else {
			op.recordPrivateError(err)
		}
		op.setPrivateOutcome("restored")
		ctx.PlainText(http.StatusOK, "success")
	}
}
