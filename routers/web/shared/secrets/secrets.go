// Copyright 2022 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package secrets

import (
	"errors"

	"gitea.dev/models/db"
	repo_model "gitea.dev/models/repo"
	secret_model "gitea.dev/models/secret"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/log"
	"gitea.dev/modules/util"
	"gitea.dev/modules/web"
	"gitea.dev/routers/web/webop"
	"gitea.dev/services/audit"
	"gitea.dev/services/context"
	"gitea.dev/services/forms"
	secret_service "gitea.dev/services/secrets"

	"go.opentelemetry.io/otel/attribute"
)

func SetSecretsContext(ctx *context.Context, ownerID, repoID int64) {
	secrets, err := db.Find[secret_model.Secret](ctx, secret_model.FindSecretsOptions{OwnerID: ownerID, RepoID: repoID})
	if err != nil {
		ctx.ServerError("FindSecrets", err)
		return
	}

	ctx.Data["Secrets"] = secrets
	ctx.Data["DataMaxLength"] = secret_model.SecretDataMaxLength
	ctx.Data["DescriptionMaxLength"] = secret_model.SecretDescriptionMaxLength
}

func secretOwnerRepoIDs(owner *user_model.User, repo *repo_model.Repository) (ownerID, repoID int64) {
	if owner != nil {
		ownerID = owner.ID
	}
	if repo != nil {
		repoID = repo.ID
	}
	return ownerID, repoID
}

func PerformSecretsPost(ctx *context.Context, owner *user_model.User, repo *repo_model.Repository, redirectURL string) {
	op := webop.StartWebOp(ctx, "web_shared_write",
		attribute.String("shared_action", "secret_put"),
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin),
	)
	defer op.End()
	form := web.GetForm[*forms.AddSecretForm](ctx)
	ownerID, repoID := secretOwnerRepoIDs(owner, repo)
	op.SetWebAttrs(attribute.Int64("scope_owner_id", ownerID), attribute.Int64("scope_repo_id", repoID))

	s, created, err := secret_service.CreateOrUpdateSecret(ctx, ownerID, repoID, form.Name, util.NormalizeStringEOL(form.Data), form.Description)
	if err != nil {
		op.Outcome("refused_invalid")
		op.Error(err)
		ctx.JSONErrorAuto(err)
		return
	}
	op.SetWebAttrs(attribute.Int64("item_id", s.ID), attribute.Int64("item_owner_id", s.OwnerID), attribute.Int64("item_repo_id", s.RepoID), attribute.Bool("secret_created", created))
	op.Outcome("done")

	actions := audit.SecretUpdate
	if created {
		actions = audit.SecretAdd
	}
	audit.RecordScoped(ctx, owner, repo, actions, "secret", s.Name)

	ctx.Flash.Success(ctx.Tr("secrets.save_success", s.Name))
	ctx.JSONRedirect(redirectURL)
}

func PerformSecretsDelete(ctx *context.Context, owner *user_model.User, repo *repo_model.Repository, redirectURL string) {
	op := webop.StartWebOp(ctx, "web_shared_write",
		attribute.String("shared_action", "secret_delete"),
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin),
	)
	defer op.End()
	id := ctx.FormInt64("id")
	ownerID, repoID := secretOwnerRepoIDs(owner, repo)
	op.SetWebAttrs(attribute.Int64("scope_owner_id", ownerID), attribute.Int64("scope_repo_id", repoID), attribute.Int64("item_id", id))

	s, err := secret_service.DeleteSecretByID(ctx, ownerID, repoID, id)
	if err != nil {
		if errors.Is(err, util.ErrNotExist) {
			op.Outcome("refused_not_found")
		} else {
			op.Fail(err)
		}
		log.Error("DeleteSecretByID(%d) failed: %v", id, err)
		ctx.JSONError(ctx.Tr("secrets.deletion.failed"))
		return
	}

	audit.RecordScoped(ctx, owner, repo, audit.SecretRemove, "secret", s.Name)
	op.SetWebAttrs(attribute.Int64("item_owner_id", s.OwnerID), attribute.Int64("item_repo_id", s.RepoID))
	if left, err := db.Count[secret_model.Secret](ctx, secret_model.FindSecretsOptions{SecretID: s.ID, RepoID: s.RepoID, OwnerID: s.OwnerID}); err != nil {
		op.Error(err)
	} else {
		op.SetWebAttrs(attribute.Bool("item_exists_after", left > 0))
	}
	op.Outcome("done")

	ctx.Flash.Success(ctx.Tr("secrets.deletion.success"))
	ctx.JSONRedirect(redirectURL)
}
