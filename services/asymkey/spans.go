// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package asymkey

import (
	"context"
	"errors"

	asymkey_model "gitea.dev/models/asymkey"
	"gitea.dev/models/db"
	deploykey_model "gitea.dev/models/deploykey"
	issues_model "gitea.dev/models/issues"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/git"
	"gitea.dev/modules/logika"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// finishSpan closes span with okOutcome, with specific when the caller names the refusal, with the generic refusal
// the error's kind gives, and otherwise fails it.
func finishSpan(span trace.Span, okOutcome, specific string, err error) {
	outcome := okOutcome
	if err != nil {
		switch {
		case specific != "":
			outcome = specific
		case errors.Is(err, util.ErrNotExist):
			outcome = "refused_not_found"
		case errors.Is(err, util.ErrPermissionDenied):
			outcome = "refused_permission"
		case errors.Is(err, util.ErrInvalidArgument):
			outcome = "refused_invalid"
		default:
			outcome = "error"
			logika.Fail(span, err)
		}
	}
	span.SetAttributes(attribute.String("outcome", outcome))
	span.End()
}

// DeletePublicKey deletes a user's SSH key or principal; only its owner or an administrator may.
func DeletePublicKey(ctx context.Context, doer *user_model.User, id int64) (err error) {
	ctx, span := logika.Tracer.Start(ctx, "user_key_delete", trace.WithAttributes(
		attribute.Int64("public_key_id", id),
		attribute.Int64("actor_user_id", doer.ID),
		attribute.Bool("actor_is_admin", doer.IsAdmin),
	))
	if key, getErr := asymkey_model.GetPublicKeyByID(ctx, id); getErr == nil {
		span.SetAttributes(attribute.Int64("public_key_owner_user_id", key.OwnerID))
	}
	defer func() {
		specific := ""
		if asymkey_model.IsErrKeyAccessDenied(err) {
			specific = "refused_access"
		}
		if err == nil {
			rows, countErr := db.GetEngine(ctx).ID(id).Count(new(asymkey_model.PublicKey))
			if countErr == nil {
				span.SetAttributes(attribute.Int64("public_key_rows_after", rows))
			}
		}
		finishSpan(span, "deleted", specific, err)
	}()
	return deletePublicKey(ctx, doer, id)
}

// DeleteDeployKey deletes a repository's deploy key.
func DeleteDeployKey(ctx context.Context, repo *repo_model.Repository, id int64) (key *deploykey_model.DeployKey, err error) {
	ctx, span := logika.Tracer.Start(ctx, "repo_deploy_key_delete", trace.WithAttributes(
		attribute.Int64("repo_id", repo.ID),
		attribute.Int64("deploy_key_id", id),
	))
	defer func() {
		if err == nil {
			rows, countErr := db.GetEngine(ctx).ID(id).Count(new(deploykey_model.DeployKey))
			if countErr == nil {
				span.SetAttributes(attribute.Int64("deploy_key_rows_after", rows))
			}
		}
		finishSpan(span, "deleted", "", err)
	}()
	return deleteDeployKey(ctx, repo, id)
}

// SignMerge decides whether a merge commit is signed, and with which key.
func SignMerge(ctx context.Context, pr *issues_model.PullRequest, u *user_model.User, gitRepo *git.Repository, baseRef, headRef string) (sign bool, key *git.SigningKey, signer *git.Signature, err error) {
	ctx, span := logika.Tracer.Start(ctx, "merge_sign_decide", trace.WithAttributes(
		attribute.Int64("pull_request_id", pr.ID),
		attribute.Int64("actor_user_id", u.ID),
		attribute.StringSlice("sign_merge_rules", setting.Repository.Signing.Merges),
	))
	defer func() {
		outcome := "signed"
		var wont *ErrWontSign
		switch {
		case errors.As(err, &wont):
			outcome = "unsigned_" + string(wont.Reason)
			span.SetAttributes(attribute.Bool("sign_key_configured", wont.Reason != noKey))
		case err != nil:
			outcome = "error"
			logika.Fail(span, err)
		default:
			span.SetAttributes(attribute.Bool("sign_key_configured", key != nil))
		}
		span.SetAttributes(attribute.String("outcome", outcome))
		span.End()
	}()
	return signMerge(ctx, pr, u, gitRepo, baseRef, headRef)
}
