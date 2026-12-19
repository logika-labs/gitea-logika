// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package setting

import (
	"errors"
	"net/http"

	asymkey_model "gitea.dev/models/asymkey"
	audit_model "gitea.dev/models/audit"
	"gitea.dev/models/db"
	deploykey_model "gitea.dev/models/deploykey"
	"gitea.dev/models/perm"
	"gitea.dev/modules/htmlutil"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/util"
	"gitea.dev/routers/web/repo/repotrace"
	asymkey_service "gitea.dev/services/asymkey"
	"gitea.dev/services/audit"
	"gitea.dev/services/context"
	"gitea.dev/services/forms"

	"go.opentelemetry.io/otel/attribute"
)

func DeployKeys(ctx *context.Context) {
	span := repotrace.StartPageView(ctx, "settings_deploy_keys")
	defer span.End()

	ctx.Data["Title"] = ctx.Tr("repo.settings.deploy_keys")
	ctx.Data["PageIsSettingsKeys"] = true
	ctx.Data["DisableSSH"] = setting.SSH.Disabled

	keys, err := db.Find[deploykey_model.DeployKey](ctx, deploykey_model.ListDeployKeysOptions{RepoID: ctx.Repo.Repository.ID})
	if err != nil {
		ctx.ServerError("ListDeployKeys", err)
		return
	}
	ctx.Data["RepoDeployKeys"] = keys
	ctx.HTML(http.StatusOK, tplDeployKeys)
}

func DeployKeysPost(ctx *context.Context) {
	span := startDeployKeyWrite(ctx, "add")
	defer span.End()

	form := context.GetFetchActionForm[*forms.AddKeyForm](ctx)
	if form == nil {
		span.Refuse("invalid_form")
		return
	}
	span.Span.SetAttributes(attribute.Bool("deploy_key_read_only_requested", !form.IsWritable))

	content, err := asymkey_model.CheckPublicKeyString(form.Content)
	if err != nil {
		span.Refuse("invalid_key")
		if db.IsErrSSHDisabled(err) {
			span.Refuse("ssh_disabled")
			ctx.JSONError(ctx.Tr("settings.ssh_disabled"))
		} else if asymkey_model.IsErrKeyUnableVerify(err) {
			ctx.JSONErrorWithField(ctx.Tr("form.unable_verify_ssh_key"), "content")
		} else if errors.Is(err, asymkey_model.ErrKeyIsPrivate) {
			ctx.JSONErrorWithField(ctx.Tr("form.must_use_public_key"), "content")
		} else {
			ctx.JSONErrorWithField(ctx.Tr("form.invalid_ssh_key", err.Error()), "content")
		}
		return
	}

	accessMode := util.Iif(form.IsWritable, perm.AccessModeWrite, perm.AccessModeRead)
	key, err := deploykey_model.AddDeployKeySSH(ctx, ctx.Repo.Repository.ID, form.Title, content, accessMode)
	if err != nil {
		span.Refuse("key_or_name_used")
		switch {
		case deploykey_model.IsErrDeployKeyAlreadyExist(err):
			ctx.JSONErrorWithField(ctx.Tr("repo.settings.key_been_used"), "content")
		case asymkey_model.IsErrKeyAlreadyExist(err):
			ctx.JSONErrorWithField(ctx.Tr("settings.ssh_key_been_used"), "content")
		case asymkey_model.IsErrKeyNameAlreadyUsed(err), deploykey_model.IsErrDeployKeyNameAlreadyUsed(err):
			ctx.JSONErrorWithField(ctx.Tr("repo.settings.key_name_used"), "title")
		default:
			ctx.ServerError("AddDeployKey", err)
		}
		return
	}
	logDeployKeyStored(ctx, span, key)

	audit.Record(ctx, audit_model.RepositoryDeployKeyAdd, ctx.Repo.Repository, "deploy_key", key.Name)
	ctx.Flash.Success(ctx.Tr("repo.settings.add_key_success", key.Name))
	ctx.JSONRedirect(ctx.Repo.RepoLink + "/settings/keys")
}

func DeleteDeployKey(ctx *context.Context) {
	span := startDeployKeyWrite(ctx, "delete")
	defer span.End()

	keyID := ctx.FormInt64("id")
	span.Span.SetAttributes(attribute.Int64("deploy_key_id", keyID))
	key, err := asymkey_service.DeleteDeployKey(ctx, ctx.Repo.Repository, keyID)
	if err != nil && !deploykey_model.IsErrDeployKeyNotExist(err) { // a key that is already gone leaves the caller with the state it asked for
		ctx.ServerError("DeleteDeployKey", err)
		return
	}
	span.Span.SetAttributes(attribute.Bool("deploy_key_exists_after", deployKeyExists(ctx, keyID)))
	if key == nil {
		span.Outcome("skipped_not_found")
	} else {
		span.Span.SetAttributes(attribute.Int64("deploy_key_repo_id", key.RepoID))
		ctx.Flash.Success(ctx.Tr("repo.settings.deploy_key_deletion_success", key.Name))
	}
	ctx.JSONRedirect(ctx.Repo.RepoLink + "/settings/keys")
}

func DeployKeyGenerateToken(ctx *context.Context) {
	span := startDeployKeyWrite(ctx, "token_generate")
	defer span.End()

	form := context.GetFetchActionForm[*forms.AddDeployTokenForm](ctx)
	if form == nil {
		span.Refuse("invalid_form")
		return
	}
	span.Span.SetAttributes(attribute.Bool("deploy_key_read_only_requested", !form.IsWritable))

	accessMode := util.Iif(form.IsWritable, perm.AccessModeWrite, perm.AccessModeRead)
	key, err := deploykey_model.AddDeployKeyToken(ctx, ctx.Repo.Repository.ID, form.Title, accessMode)
	if err != nil {
		if deploykey_model.IsErrDeployKeyNameAlreadyUsed(err) {
			span.Refuse("key_or_name_used")
			ctx.JSONErrorWithField(ctx.Tr("repo.settings.key_name_used"), "title")
		} else {
			ctx.ServerError("AddDeployToken", err)
		}
		return
	}
	logDeployKeyStored(ctx, span, key)

	audit.Record(ctx, audit_model.RepositoryDeployKeyAdd, ctx.Repo.Repository, "deploy_key", key.Name)

	ctx.Flash.Success(ctx.Tr("repo.settings.generate_deploy_token_success", htmlutil.HTMLFormat("<code>%s</code>", key.Token)))
	ctx.JSONRedirect(ctx.Repo.RepoLink + "/settings/keys")
}

func DeployKeyRegenerateToken(ctx *context.Context) {
	span := startDeployKeyWrite(ctx, "token_regenerate")
	defer span.End()

	keyID := ctx.FormInt64("id")
	span.Span.SetAttributes(attribute.Int64("deploy_key_id", keyID))
	key, err := deploykey_model.RegenerateDeployKeyToken(ctx, ctx.Repo.Repository.ID, keyID)
	if err != nil {
		if deploykey_model.IsErrDeployKeyNotExist(err) {
			span.Refuse("not_found")
			ctx.JSONErrorNotFound()
		} else {
			ctx.ServerError("RegenerateDeployToken", err)
		}
		return
	}
	logDeployKeyStored(ctx, span, key)
	ctx.Flash.Success(ctx.Tr("repo.settings.regenerate_deploy_token_success", htmlutil.HTMLFormat("<code>%s</code>", key.Token)))
	ctx.JSONRedirect(ctx.Repo.RepoLink + "/settings/keys")
}
