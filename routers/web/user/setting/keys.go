// Copyright 2014 The Gogs Authors. All rights reserved.
// Copyright 2018 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package setting

import (
	"errors"
	"net/http"

	asymkey_model "gitea.dev/models/asymkey"
	audit_model "gitea.dev/models/audit"
	"gitea.dev/models/db"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/templates"
	"gitea.dev/modules/web"
	"gitea.dev/routers/web/webop"
	asymkey_service "gitea.dev/services/asymkey"
	"gitea.dev/services/audit"
	"gitea.dev/services/context"
	"gitea.dev/services/forms"

	"go.opentelemetry.io/otel/attribute"
)

const (
	tplSettingsKeys templates.TplName = "user/settings/keys"
)

// Keys render user's SSH/GPG public keys page
func Keys(ctx *context.Context) {
	op := startSettingsPage(ctx, "keys")
	defer op.End()
	if user_model.IsFeatureDisabledWithLoginType(ctx.Doer, setting.UserFeatureManageSSHKeys, setting.UserFeatureManageGPGKeys) {
		op.Outcome("refused_feature_disabled")
		ctx.NotFound(errors.New("keys setting is not allowed to be changed"))
		return
	}
	op.Outcome("shown")

	ctx.Data["Title"] = ctx.Tr("settings.ssh_gpg_keys")
	ctx.Data["PageIsSettingsKeys"] = true
	ctx.Data["DisableSSH"] = setting.SSH.Disabled
	ctx.Data["BuiltinSSH"] = setting.SSH.StartBuiltinServer
	ctx.Data["AllowPrincipals"] = setting.SSH.AuthorizedPrincipalsEnabled

	loadKeysData(ctx)

	ctx.HTML(http.StatusOK, tplSettingsKeys)
}

// KeysPost response for change user's SSH/GPG keys
func KeysPost(ctx *context.Context) {
	form := web.GetForm[*forms.AddKeyForm](ctx)
	op := webop.StartWebOp(ctx, "web_settings_key_add",
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.String("key_type", form.Type),
		attribute.Bool("ssh_keys_management_disabled", user_model.IsFeatureDisabledWithLoginType(ctx.Doer, setting.UserFeatureManageSSHKeys)),
		attribute.Bool("gpg_keys_management_disabled", user_model.IsFeatureDisabledWithLoginType(ctx.Doer, setting.UserFeatureManageGPGKeys)),
	)
	defer op.End()
	ctx.Data["Title"] = ctx.Tr("settings_title")
	ctx.Data["PageIsSettingsKeys"] = true
	ctx.Data["DisableSSH"] = setting.SSH.Disabled
	ctx.Data["BuiltinSSH"] = setting.SSH.StartBuiltinServer
	ctx.Data["AllowPrincipals"] = setting.SSH.AuthorizedPrincipalsEnabled

	if ctx.HasError() {
		op.Outcome("refused_form_invalid")
		loadKeysData(ctx)

		ctx.HTML(http.StatusOK, tplSettingsKeys)
		return
	}
	switch form.Type {
	case "principal":
		content, err := asymkey_model.CheckPrincipalKeyString(ctx, ctx.Doer, form.Content)
		if err != nil {
			op.Outcome("refused_invalid_key")
			if db.IsErrSSHDisabled(err) {
				ctx.Flash.Info(ctx.Tr("settings.ssh_disabled"))
			} else {
				ctx.Flash.Error(ctx.Tr("form.invalid_ssh_principal", err.Error()))
			}
			ctx.Redirect(setting.AppSubURL + "/user/settings/keys")
			return
		}
		key, err := asymkey_service.AddPrincipalKey(ctx, ctx.Doer.ID, content, 0)
		if err != nil {
			ctx.Data["HasPrincipalError"] = true
			switch {
			case asymkey_model.IsErrKeyAlreadyExist(err), asymkey_model.IsErrKeyNameAlreadyUsed(err):
				op.Outcome("refused_key_taken")
				loadKeysData(ctx)

				ctx.Data["Err_Content"] = true
				ctx.RenderWithErrDeprecated(ctx.Tr("settings.ssh_principal_been_used"), tplSettingsKeys, &form)
			default:
				op.Fail(err)
				ctx.ServerError("AddPrincipalKey", err)
			}
			return
		}
		op.SetWebAttrs(attribute.Int64("key_owner_id", key.OwnerID))
		op.Outcome("added")

		audit.Record(ctx, audit_model.UserKeyPrincipalAdd, ctx.Doer, "key", key.Name)

		ctx.Flash.Success(ctx.Tr("settings.add_principal_success", form.Content))
		ctx.Redirect(setting.AppSubURL + "/user/settings/keys")
	case "gpg":
		if user_model.IsFeatureDisabledWithLoginType(ctx.Doer, setting.UserFeatureManageGPGKeys) {
			op.Outcome("refused_feature_disabled")
			ctx.NotFound(errors.New("gpg keys setting is not allowed to be visited"))
			return
		}

		token := asymkey_model.VerificationToken(ctx.Doer, 1)
		lastToken := asymkey_model.VerificationToken(ctx.Doer, 0)

		keys, err := asymkey_model.AddGPGKey(ctx, ctx.Doer.ID, form.Content, token, form.Signature)
		if err != nil && asymkey_model.IsErrGPGInvalidTokenSignature(err) {
			keys, err = asymkey_model.AddGPGKey(ctx, ctx.Doer.ID, form.Content, lastToken, form.Signature)
		}
		if err != nil {
			ctx.Data["HasGPGError"] = true
			var errInvalidTokenSignature asymkey_model.ErrGPGInvalidTokenSignature
			var errNoEmailFound asymkey_model.ErrGPGNoEmailFound
			switch {
			case asymkey_model.IsErrGPGKeyParsing(err):
				op.Outcome("refused_invalid_key")
				ctx.Flash.Error(ctx.Tr("form.invalid_gpg_key", err.Error()))
				ctx.Redirect(setting.AppSubURL + "/user/settings/keys")
			case asymkey_model.IsErrGPGKeyIDAlreadyUsed(err):
				op.Outcome("refused_key_taken")
				loadKeysData(ctx)

				ctx.Data["Err_Content"] = true
				ctx.RenderWithErrDeprecated(ctx.Tr("settings.gpg_key_id_used"), tplSettingsKeys, &form)
			case errors.As(err, &errInvalidTokenSignature):
				op.Outcome("refused_invalid_signature")
				loadKeysData(ctx)
				ctx.Data["Err_Content"] = true
				ctx.Data["Err_Signature"] = true
				keyID := errInvalidTokenSignature.ID
				ctx.Data["KeyID"] = keyID
				ctx.Data["PaddedKeyID"] = asymkey_model.PaddedKeyID(keyID)
				ctx.RenderWithErrDeprecated(ctx.Tr("settings.gpg_invalid_token_signature"), tplSettingsKeys, &form)
			case errors.As(err, &errNoEmailFound):
				op.Outcome("refused_no_verified_email")
				loadKeysData(ctx)

				ctx.Data["Err_Content"] = true
				ctx.Data["Err_Signature"] = true
				keyID := errNoEmailFound.ID
				ctx.Data["KeyID"] = keyID
				ctx.Data["PaddedKeyID"] = asymkey_model.PaddedKeyID(keyID)
				ctx.RenderWithErrDeprecated(ctx.Tr("settings.gpg_no_key_email_found"), tplSettingsKeys, &form)
			default:
				op.Fail(err)
				ctx.ServerError("AddPublicKey", err)
			}
			return
		}
		op.SetWebAttrs(attribute.Int64("gpg_keys_added", int64(len(keys))))
		if len(keys) > 0 {
			op.SetWebAttrs(attribute.Int64("key_owner_id", keys[0].OwnerID))
		}
		op.Outcome("added")
		keyIDs := ""
		for _, key := range keys {
			keyIDs += key.KeyID
			keyIDs += ", "

			audit.Record(ctx, audit_model.UserKeyGPGAdd, ctx.Doer, "gpg_key_id", key.KeyID)
		}
		if len(keyIDs) > 0 {
			keyIDs = keyIDs[:len(keyIDs)-2]
		}
		ctx.Flash.Success(ctx.Tr("settings.add_gpg_key_success", keyIDs))
		ctx.Redirect(setting.AppSubURL + "/user/settings/keys")
	case "verify_gpg":
		token := asymkey_model.VerificationToken(ctx.Doer, 1)
		lastToken := asymkey_model.VerificationToken(ctx.Doer, 0)

		keyID, err := asymkey_model.VerifyGPGKey(ctx, ctx.Doer.ID, form.KeyID, token, form.Signature)
		if err != nil && asymkey_model.IsErrGPGInvalidTokenSignature(err) {
			keyID, err = asymkey_model.VerifyGPGKey(ctx, ctx.Doer.ID, form.KeyID, lastToken, form.Signature)
		}
		if err != nil {
			ctx.Data["HasGPGVerifyError"] = true
			var errInvalidTokenSignature asymkey_model.ErrGPGInvalidTokenSignature
			switch {
			case errors.As(err, &errInvalidTokenSignature):
				op.Outcome("refused_invalid_signature")
				loadKeysData(ctx)
				ctx.Data["VerifyingID"] = form.KeyID
				ctx.Data["Err_Signature"] = true
				keyID := errInvalidTokenSignature.ID
				ctx.Data["KeyID"] = keyID
				ctx.Data["PaddedKeyID"] = asymkey_model.PaddedKeyID(keyID)
				ctx.RenderWithErrDeprecated(ctx.Tr("settings.gpg_invalid_token_signature"), tplSettingsKeys, &form)
			default:
				op.Fail(err)
				ctx.ServerError("VerifyGPG", err)
			}
			return
		}
		op.Outcome("verified")
		ctx.Flash.Success(ctx.Tr("settings.verify_gpg_key_success", keyID))
		ctx.Redirect(setting.AppSubURL + "/user/settings/keys")
	case "ssh":
		if user_model.IsFeatureDisabledWithLoginType(ctx.Doer, setting.UserFeatureManageSSHKeys) {
			op.Outcome("refused_feature_disabled")
			ctx.NotFound(errors.New("ssh keys setting is not allowed to be visited"))
			return
		}

		content, err := asymkey_model.CheckPublicKeyString(form.Content)
		if err != nil {
			op.Outcome("refused_invalid_key")
			if db.IsErrSSHDisabled(err) {
				ctx.Flash.Info(ctx.Tr("settings.ssh_disabled"))
			} else if asymkey_model.IsErrKeyUnableVerify(err) {
				ctx.Flash.Info(ctx.Tr("form.unable_verify_ssh_key"))
			} else if err == asymkey_model.ErrKeyIsPrivate {
				ctx.Flash.Error(ctx.Tr("form.must_use_public_key"))
			} else {
				ctx.Flash.Error(ctx.Tr("form.invalid_ssh_key", err.Error()))
			}
			ctx.Redirect(setting.AppSubURL + "/user/settings/keys")
			return
		}

		key, err := asymkey_model.AddPublicKey(ctx, ctx.Doer.ID, form.Title, content, 0, false)
		if err != nil {
			ctx.Data["HasSSHError"] = true
			switch {
			case asymkey_model.IsErrKeyAlreadyExist(err):
				op.Outcome("refused_key_taken")
				loadKeysData(ctx)

				ctx.Data["Err_Content"] = true
				ctx.RenderWithErrDeprecated(ctx.Tr("settings.ssh_key_been_used"), tplSettingsKeys, &form)
			case asymkey_model.IsErrKeyNameAlreadyUsed(err):
				op.Outcome("refused_name_taken")
				loadKeysData(ctx)

				ctx.Data["Err_Title"] = true
				ctx.RenderWithErrDeprecated(ctx.Tr("settings.ssh_key_name_used"), tplSettingsKeys, &form)
			case asymkey_model.IsErrKeyUnableVerify(err):
				op.Outcome("refused_invalid_key")
				ctx.Flash.Info(ctx.Tr("form.unable_verify_ssh_key"))
				ctx.Redirect(setting.AppSubURL + "/user/settings/keys")
			default:
				op.Fail(err)
				ctx.ServerError("AddPublicKey", err)
			}
			return
		}
		op.SetWebAttrs(attribute.Int64("key_owner_id", key.OwnerID))
		op.Outcome("added")

		audit.Record(ctx, audit_model.UserKeySSHAdd, ctx.Doer, "fingerprint", key.Fingerprint)

		ctx.Flash.Success(ctx.Tr("settings.add_key_success", form.Title))
		ctx.Redirect(setting.AppSubURL + "/user/settings/keys")
	case "verify_ssh":
		if user_model.IsFeatureDisabledWithLoginType(ctx.Doer, setting.UserFeatureManageSSHKeys) {
			op.Outcome("refused_feature_disabled")
			ctx.NotFound(errors.New("ssh keys setting is not allowed to be visited"))
			return
		}

		token := asymkey_model.VerificationToken(ctx.Doer, 1)
		lastToken := asymkey_model.VerificationToken(ctx.Doer, 0)

		fingerprint, err := asymkey_model.VerifySSHKey(ctx, ctx.Doer.ID, form.Fingerprint, token, form.Signature)
		if err != nil && asymkey_model.IsErrSSHInvalidTokenSignature(err) {
			fingerprint, err = asymkey_model.VerifySSHKey(ctx, ctx.Doer.ID, form.Fingerprint, lastToken, form.Signature)
		}
		if err != nil {
			ctx.Data["HasSSHVerifyError"] = true
			var errInvalidTokenSignature asymkey_model.ErrSSHInvalidTokenSignature
			switch {
			case errors.As(err, &errInvalidTokenSignature):
				op.Outcome("refused_invalid_signature")
				loadKeysData(ctx)
				ctx.Data["Err_Signature"] = true
				ctx.Data["Fingerprint"] = errInvalidTokenSignature.Fingerprint
				ctx.RenderWithErrDeprecated(ctx.Tr("settings.ssh_invalid_token_signature"), tplSettingsKeys, &form)
			default:
				op.Fail(err)
				ctx.ServerError("VerifySSH", err)
			}
			return
		}
		op.Outcome("verified")
		ctx.Flash.Success(ctx.Tr("settings.verify_ssh_key_success", fingerprint))
		ctx.Redirect(setting.AppSubURL + "/user/settings/keys")

	default:
		op.Outcome("refused_unknown_key_type")
		ctx.Flash.Warning("Function not implemented")
		ctx.Redirect(setting.AppSubURL + "/user/settings/keys")
	}
}

// DeleteKey response for delete user's SSH/GPG key
func DeleteKey(ctx *context.Context) {
	op := webop.StartWebOp(ctx, "web_settings_key_delete",
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.String("key_type", ctx.FormString("type")),
		attribute.Int64("key_id", ctx.FormInt64("id")),
		attribute.Bool("ssh_keys_management_disabled", user_model.IsFeatureDisabledWithLoginType(ctx.Doer, setting.UserFeatureManageSSHKeys)),
		attribute.Bool("gpg_keys_management_disabled", user_model.IsFeatureDisabledWithLoginType(ctx.Doer, setting.UserFeatureManageGPGKeys)),
	)
	defer op.End()
	switch ctx.FormString("type") {
	case "gpg":
		if user_model.IsFeatureDisabledWithLoginType(ctx.Doer, setting.UserFeatureManageGPGKeys) {
			op.Outcome("refused_feature_disabled")
			ctx.JSONError("gpg keys setting is not allowed to be visited")
			return
		}
		key, err := asymkey_model.GetGPGKeyForUserByID(ctx, ctx.Doer.ID, ctx.FormInt64("id"))
		if err != nil && !asymkey_model.IsErrGPGKeyNotExist(err) {
			op.Fail(err)
			ctx.ServerError("GetGPGKeyForUserByID", err)
			return
		}
		if err := asymkey_model.DeleteGPGKey(ctx, ctx.Doer, ctx.FormInt64("id")); err != nil {
			op.Fail(err)
			ctx.JSONError("Failed to delete PGP key")
			return
		}
		if key != nil {
			op.SetWebAttrs(attribute.Int64("key_owner_id", key.OwnerID))
			op.Outcome("deleted")
			audit.Record(ctx, audit_model.UserKeyGPGRemove, ctx.Doer, "gpg_key_id", key.KeyID)
		} else {
			op.Outcome("skipped_not_found")
		}
		ctx.Flash.Success(ctx.Tr("settings.gpg_key_deletion_success"))
	case "ssh":
		if user_model.IsFeatureDisabledWithLoginType(ctx.Doer, setting.UserFeatureManageSSHKeys) {
			op.Outcome("refused_feature_disabled")
			ctx.JSONError("ssh keys setting is not allowed to be visited")
			return
		}

		keyID := ctx.FormInt64("id")
		setPublicKeyOwner(ctx, op, keyID)
		external, err := asymkey_model.PublicKeyIsExternallyManaged(ctx, keyID)
		if err != nil {
			op.Fail(err)
			ctx.ServerError("sshKeysExternalManaged", err)
			return
		}
		op.SetWebAttrs(attribute.Bool("key_externally_managed", external))
		if external {
			op.Outcome("refused_externally_managed")
			ctx.JSONError(ctx.Tr("settings.ssh_externally_managed"))
			return
		}
		if err := asymkey_service.DeletePublicKey(ctx, ctx.Doer, keyID); err != nil {
			keyDeleteRefusal(op, err)
			ctx.JSONError("Failed to delete SSH key")
			return
		}
		op.Outcome("deleted")
		ctx.Flash.Success(ctx.Tr("settings.ssh_key_deletion_success"))
	case "principal":
		setPublicKeyOwner(ctx, op, ctx.FormInt64("id"))
		if err := asymkey_service.DeletePublicKey(ctx, ctx.Doer, ctx.FormInt64("id")); err != nil {
			keyDeleteRefusal(op, err)
			ctx.JSONError("Failed to delete SSH principal key")
			return
		}
		op.Outcome("deleted")
		ctx.Flash.Success(ctx.Tr("settings.ssh_principal_deletion_success"))
	default:
		op.Outcome("refused_unknown_key_type")
		ctx.JSONError("unsupported key type")
		return
	}
	ctx.JSONRedirect(setting.AppSubURL + "/user/settings/keys")
}

func loadKeysData(ctx *context.Context) {
	keys, err := db.Find[asymkey_model.PublicKey](ctx, asymkey_model.FindPublicKeyOptions{
		OwnerID:    ctx.Doer.ID,
		NotKeytype: asymkey_model.KeyTypePrincipal,
	})
	if err != nil {
		ctx.ServerError("ListPublicKeys", err)
		return
	}
	ctx.Data["Keys"] = keys

	externalKeys, err := asymkey_model.PublicKeysAreExternallyManaged(ctx, keys)
	if err != nil {
		ctx.ServerError("ListPublicKeys", err)
		return
	}
	ctx.Data["ExternalKeys"] = externalKeys

	gpgkeys, err := db.Find[asymkey_model.GPGKey](ctx, asymkey_model.FindGPGKeyOptions{
		ListOptions: db.ListOptionsAll,
		OwnerID:     ctx.Doer.ID,
	})
	if err != nil {
		ctx.ServerError("ListGPGKeys", err)
		return
	}
	if err := asymkey_model.GPGKeyList(gpgkeys).LoadSubKeys(ctx); err != nil {
		ctx.ServerError("LoadSubKeys", err)
		return
	}
	ctx.Data["GPGKeys"] = gpgkeys
	tokenToSign := asymkey_model.VerificationToken(ctx.Doer, 1)

	// generate a new aes cipher using the token
	ctx.Data["TokenToSign"] = tokenToSign

	principals, err := db.Find[asymkey_model.PublicKey](ctx, asymkey_model.FindPublicKeyOptions{
		ListOptions: db.ListOptionsAll,
		OwnerID:     ctx.Doer.ID,
		KeyTypes:    []asymkey_model.KeyType{asymkey_model.KeyTypePrincipal},
	})
	if err != nil {
		ctx.ServerError("ListPrincipalKeys", err)
		return
	}
	ctx.Data["Principals"] = principals

	ctx.Data["VerifyingID"] = ctx.FormString("verify_gpg")
	ctx.Data["VerifyingFingerprint"] = ctx.FormString("verify_ssh")
}

// setPublicKeyOwner logs whose key the delete names, looked up apart from the delete's own ownership check.
func setPublicKeyOwner(ctx *context.Context, op *webop.Op, keyID int64) {
	key, err := asymkey_model.GetPublicKeyByID(ctx, keyID)
	if err == nil {
		op.SetWebAttrs(attribute.Int64("key_owner_id", key.OwnerID))
	} else if !asymkey_model.IsErrKeyNotExist(err) {
		op.Error(err)
	}
}

// keyDeleteRefusal tells a key the doer may not delete from a delete that broke, which the answer hides.
func keyDeleteRefusal(op *webop.Op, err error) {
	switch {
	case asymkey_model.IsErrKeyNotExist(err):
		op.Outcome("refused_not_found")
	case asymkey_model.IsErrKeyAccessDenied(err):
		op.Outcome("refused_not_owned")
	default:
		op.Fail(err)
	}
}
