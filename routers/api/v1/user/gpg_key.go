// Copyright 2017 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package user

import (
	"net/http"
	"strings"

	asymkey_model "gitea.dev/models/asymkey"
	"gitea.dev/models/db"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/setting"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/web"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/context"
	"gitea.dev/services/convert"

	"go.opentelemetry.io/otel/attribute"
)

func listGPGKeys(ctx *context.APIContext, uid int64, listOptions db.ListOptions) {
	keys, total, err := db.FindAndCount[asymkey_model.GPGKey](ctx, asymkey_model.FindGPGKeyOptions{
		ListOptions: listOptions,
		OwnerID:     uid,
	})
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	if err := asymkey_model.GPGKeyList(keys).LoadSubKeys(ctx); err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	apiKeys := make([]*api.GPGKey, len(keys))
	otherOwner := 0
	for i := range keys {
		if keys[i].OwnerID != uid {
			otherOwner++
		}
		apiKeys[i] = convert.ToGPGKey(keys[i])
	}
	utils.LogCurrentAPIAttrs(ctx, listAttrs(ctx, uid, listOptions.PageSize, len(apiKeys), total, otherOwner, 0)...)

	ctx.SetTotalCountHeader(total)
	ctx.JSON(http.StatusOK, &apiKeys)
}

// ListGPGKeys get the GPG key list of a user
func ListGPGKeys(ctx *context.APIContext) {
	// swagger:operation GET /users/{username}/gpg_keys user userListGPGKeys
	// ---
	// summary: List the given user's GPG keys
	// produces:
	// - application/json
	// parameters:
	// - name: username
	//   in: path
	//   description: username of the user whose GPG key list is to be obtained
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
	// responses:
	//   "200":
	//     "$ref": "#/responses/GPGKeyList"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_user_list", attribute.String("api_operation", "user.ListGPGKeys"))
	defer span.End()

	listGPGKeys(ctx, ctx.ContextUser.ID, utils.GetListOptions(ctx))
}

// ListMyGPGKeys get the GPG key list of the authenticated user
func ListMyGPGKeys(ctx *context.APIContext) {
	// swagger:operation GET /user/gpg_keys user userCurrentListGPGKeys
	// ---
	// summary: List the authenticated user's GPG keys
	// parameters:
	// - name: page
	//   in: query
	//   description: page number of results to return (1-based)
	//   type: integer
	// - name: limit
	//   in: query
	//   description: page size of results
	//   type: integer
	// produces:
	// - application/json
	// responses:
	//   "200":
	//     "$ref": "#/responses/GPGKeyList"
	//   "401":
	//     "$ref": "#/responses/unauthorized"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	span := utils.StartAPISpan(ctx, "api_user_list", attribute.String("api_operation", "user.ListMyGPGKeys"))
	defer span.End()

	listGPGKeys(ctx, ctx.Doer.ID, utils.GetListOptions(ctx))
}

// GetGPGKey get the GPG key based on a id
func GetGPGKey(ctx *context.APIContext) {
	// swagger:operation GET /user/gpg_keys/{id} user userCurrentGetGPGKey
	// ---
	// summary: Get a GPG key
	// produces:
	// - application/json
	// parameters:
	// - name: id
	//   in: path
	//   description: id of key to get
	//   type: integer
	//   format: int64
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/GPGKey"
	//   "401":
	//     "$ref": "#/responses/unauthorized"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_user_read", attribute.String("api_operation", "user.GetGPGKey"))
	defer span.End()

	key, err := asymkey_model.GetGPGKeyForUserByID(ctx, ctx.Doer.ID, ctx.PathParamInt64("id"))
	if err != nil {
		if asymkey_model.IsErrGPGKeyNotExist(err) {
			ctx.APIErrorNotFound()
		} else {
			ctx.APIErrorInternal(err)
		}
		return
	}
	span.LogAPIAttrs(attribute.Int64("key_id", key.ID), attribute.Int64("key_owner_id", key.OwnerID))
	if err := key.LoadSubKeys(ctx); err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	ctx.JSON(http.StatusOK, convert.ToGPGKey(key))
}

// CreateUserGPGKey creates new GPG key to given user by ID.
func CreateUserGPGKey(ctx *context.APIContext, form api.CreateGPGKeyOption, uid int64) {
	disabled := user_model.IsFeatureDisabledWithLoginType(ctx.Doer, setting.UserFeatureManageGPGKeys)
	utils.LogCurrentAPIAttrs(ctx, attribute.Int64("user_id", uid), attribute.Bool("gpg_keys_management_disabled", disabled), attribute.Int("signature_length", len(form.Signature)))
	if disabled {
		utils.CurrentAPISpan(ctx).Outcome("refused_feature_disabled")
		ctx.APIErrorNotFound("gpg keys setting is not allowed to be changed")
		return
	}

	token := asymkey_model.VerificationToken(ctx.Doer, 1)
	lastToken := asymkey_model.VerificationToken(ctx.Doer, 0)

	keys, err := asymkey_model.AddGPGKey(ctx, uid, form.ArmoredKey, token, form.Signature)
	if err != nil && asymkey_model.IsErrGPGInvalidTokenSignature(err) {
		keys, err = asymkey_model.AddGPGKey(ctx, uid, form.ArmoredKey, lastToken, form.Signature)
	}
	if err != nil {
		HandleAddGPGKeyError(ctx, err, token)
		return
	}
	logStoredGPGKey(ctx, keys[0].ID)
	ctx.JSON(http.StatusCreated, convert.ToGPGKey(keys[0]))
}

// GetVerificationToken returns the current token to be signed for this user
func GetVerificationToken(ctx *context.APIContext) {
	// swagger:operation GET /user/gpg_key_token user getVerificationToken
	// ---
	// summary: Get a Token to verify
	// produces:
	// - text/plain
	// parameters:
	// responses:
	//   "200":
	//     "$ref": "#/responses/string"
	//   "401":
	//     "$ref": "#/responses/unauthorized"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_read", attribute.String("api_operation", "user.GetVerificationToken"))
	defer span.End()

	token := asymkey_model.VerificationToken(ctx.Doer, 1)
	ctx.PlainText(http.StatusOK, token)
}

// VerifyUserGPGKey creates new GPG key to given user by ID.
func VerifyUserGPGKey(ctx *context.APIContext) {
	// swagger:operation POST /user/gpg_key_verify user userVerifyGPGKey
	// ---
	// summary: Verify a GPG key
	// consumes:
	// - application/json
	// produces:
	// - application/json
	// responses:
	//   "201":
	//     "$ref": "#/responses/GPGKey"
	//   "401":
	//     "$ref": "#/responses/unauthorized"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "422":
	//     "$ref": "#/responses/validationError"
	span := utils.StartAPISpan(ctx, "api_user_verify_user_gpg_key")
	defer span.End()

	form := web.GetForm[*api.VerifyGPGKeyOption](ctx)
	token := asymkey_model.VerificationToken(ctx.Doer, 1)
	lastToken := asymkey_model.VerificationToken(ctx.Doer, 0)

	span.LogAPIAttrs(attribute.Int("gpg_key_id_length", len(form.KeyID)), attribute.Int("signature_length", len(form.Signature)))
	form.KeyID = strings.TrimLeft(form.KeyID, "0")
	if form.KeyID == "" {
		ctx.APIErrorNotFound()
		return
	}

	_, err := asymkey_model.VerifyGPGKey(ctx, ctx.Doer.ID, form.KeyID, token, form.Signature)
	if err != nil && asymkey_model.IsErrGPGInvalidTokenSignature(err) {
		_, err = asymkey_model.VerifyGPGKey(ctx, ctx.Doer.ID, form.KeyID, lastToken, form.Signature)
	}

	if err != nil {
		if asymkey_model.IsErrGPGInvalidTokenSignature(err) {
			ctx.APIError(http.StatusUnprocessableEntity, "The provided GPG key, signature and token do not match or token is out of date. Provide a valid signature for the token: "+token)
			return
		}
		span.Fail(err) // a key id the actor does not own is answered 500 too, and the handler goes on
		ctx.APIErrorInternal(err)
	}

	keys, err := db.Find[asymkey_model.GPGKey](ctx, asymkey_model.FindGPGKeyOptions{
		KeyID:          form.KeyID,
		IncludeSubKeys: true,
	})
	if err != nil {
		if asymkey_model.IsErrGPGKeyNotExist(err) {
			ctx.APIErrorNotFound()
		} else {
			ctx.APIErrorInternal(err)
		}
		return
	}
	span.LogAPIAttrs(attribute.Int("gpg_keys_found", len(keys)))
	if len(keys) > 0 {
		logStoredGPGKey(ctx, keys[0].ID)
	}
	ctx.JSON(http.StatusOK, convert.ToGPGKey(keys[0]))
}

// swagger:parameters userCurrentPostGPGKey
type swaggerUserCurrentPostGPGKey struct {
	// in:body
	Form api.CreateGPGKeyOption
}

// CreateGPGKey create a GPG key belonging to the authenticated user
func CreateGPGKey(ctx *context.APIContext) {
	// swagger:operation POST /user/gpg_keys user userCurrentPostGPGKey
	// ---
	// summary: Create a GPG key
	// consumes:
	// - application/json
	// produces:
	// - application/json
	// responses:
	//   "201":
	//     "$ref": "#/responses/GPGKey"
	//   "401":
	//     "$ref": "#/responses/unauthorized"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "422":
	//     "$ref": "#/responses/validationError"
	span := utils.StartAPISpan(ctx, "api_user_create_gpg_key")
	defer span.End()

	form := web.GetForm[*api.CreateGPGKeyOption](ctx)
	CreateUserGPGKey(ctx, *form, ctx.Doer.ID)
}

// DeleteGPGKey remove a GPG key belonging to the authenticated user
func DeleteGPGKey(ctx *context.APIContext) {
	// swagger:operation DELETE /user/gpg_keys/{id} user userCurrentDeleteGPGKey
	// ---
	// summary: Remove a GPG key
	// produces:
	// - application/json
	// parameters:
	// - name: id
	//   in: path
	//   description: id of key to delete
	//   type: integer
	//   format: int64
	//   required: true
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "401":
	//     "$ref": "#/responses/unauthorized"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_user_delete_gpg_key")
	defer span.End()

	disabled := user_model.IsFeatureDisabledWithLoginType(ctx.Doer, setting.UserFeatureManageGPGKeys)
	span.LogAPIAttrs(attribute.Bool("gpg_keys_management_disabled", disabled))
	if disabled {
		span.Outcome("refused_feature_disabled")
		ctx.APIErrorNotFound("gpg keys setting is not allowed to be changed")
		return
	}

	id := ctx.PathParamInt64("id")
	found, has, err := db.GetByID[asymkey_model.GPGKey](ctx, id)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	var ownerID int64
	if has {
		ownerID = found.OwnerID
	}
	span.LogAPIAttrs(attribute.Int64("key_id", id), attribute.Int64("key_owner_id", ownerID))

	if err := asymkey_model.DeleteGPGKey(ctx, ctx.Doer, id); err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	if exists, err := db.ExistByID[asymkey_model.GPGKey](ctx, id); err != nil {
		span.Fail(err)
	} else {
		span.LogAPIAttrs(attribute.Bool("key_exists_after", exists))
	}

	ctx.Status(http.StatusNoContent)
}

// HandleAddGPGKeyError handle add GPGKey error
func HandleAddGPGKeyError(ctx *context.APIContext, err error, token string) {
	defer func() { utils.LogCurrentAPIAttrs(ctx, attribute.String("gpg_key_error_kind", gpgKeyErrorKind(err))) }()
	switch {
	case asymkey_model.IsErrGPGKeyIDAlreadyUsed(err):
		ctx.APIError(http.StatusUnprocessableEntity, "A key with the same id already exists")
	case asymkey_model.IsErrGPGKeyParsing(err):
		ctx.APIError(http.StatusUnprocessableEntity, err.Error())
	case asymkey_model.IsErrGPGNoEmailFound(err):
		ctx.APIError(http.StatusNotFound, "None of the emails attached to the GPG key could be found. It may still be added if you provide a valid signature for the token: "+token)
	case asymkey_model.IsErrGPGInvalidTokenSignature(err):
		ctx.APIError(http.StatusUnprocessableEntity, "The provided GPG key, signature and token do not match or token is out of date. Provide a valid signature for the token: "+token)
	default:
		ctx.APIErrorInternal(err)
	}
}

func gpgKeyErrorKind(err error) string {
	switch {
	case asymkey_model.IsErrGPGKeyIDAlreadyUsed(err):
		return "key_id_used"
	case asymkey_model.IsErrGPGKeyParsing(err):
		return "unparsable"
	case asymkey_model.IsErrGPGNoEmailFound(err):
		return "no_email_found"
	case asymkey_model.IsErrGPGInvalidTokenSignature(err):
		return "invalid_signature"
	}
	return "other"
}

// logStoredGPGKey reads the key back by its id alone, so the rule sees whose it is as stored.
func logStoredGPGKey(ctx *context.APIContext, id int64) {
	stored, has, err := db.GetByID[asymkey_model.GPGKey](ctx, id)
	if err != nil {
		utils.CurrentAPISpan(ctx).Fail(err)
		return
	}
	if has {
		utils.LogCurrentAPIAttrs(ctx, attribute.Int64("key_id", stored.ID), attribute.Int64("gpg_key_owner_id_after", stored.OwnerID), attribute.Bool("gpg_key_verified_after", stored.Verified))
	}
}
