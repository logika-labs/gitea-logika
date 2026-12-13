// Copyright 2015 The Gogs Authors. All rights reserved.
// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package admin

import (
	"errors"
	"fmt"
	"go.opentelemetry.io/otel/attribute"
	"net/http"

	asymkey_model "gitea.dev/models/asymkey"
	audit_model "gitea.dev/models/audit"
	"gitea.dev/models/auth"
	"gitea.dev/models/db"
	org_model "gitea.dev/models/organization"
	packages_model "gitea.dev/models/packages"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/auth/password"
	"gitea.dev/modules/log"
	"gitea.dev/modules/optional"
	"gitea.dev/modules/setting"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/web"
	"gitea.dev/routers/api/v1/user"
	"gitea.dev/routers/api/v1/utils"
	asymkey_service "gitea.dev/services/asymkey"
	"gitea.dev/services/audit"
	"gitea.dev/services/context"
	"gitea.dev/services/convert"
	"gitea.dev/services/mailer"
	user_service "gitea.dev/services/user"
)

func parseAuthSource(ctx *context.APIContext, u *user_model.User, sourceID int64) {
	if sourceID == 0 {
		return
	}

	source, err := auth.GetSourceByID(ctx, sourceID)
	if err != nil {
		if auth.IsErrSourceNotExist(err) {
			ctx.APIError(http.StatusUnprocessableEntity, err.Error())
		} else {
			ctx.APIErrorInternal(err)
		}
		return
	}

	u.LoginType = source.Type
	u.LoginSource = source.ID
}

// CreateUser create a user
func CreateUser(ctx *context.APIContext) {
	// swagger:operation POST /admin/users admin adminCreateUser
	// ---
	// summary: Create a user
	// consumes:
	// - application/json
	// produces:
	// - application/json
	// parameters:
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/CreateUserOption"
	// responses:
	//   "201":
	//     "$ref": "#/responses/User"
	//   "400":
	//     "$ref": "#/responses/error"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "409":
	//     "$ref": "#/responses/error"
	//   "422":
	//     "$ref": "#/responses/validationError"

	form := web.GetForm[*api.CreateUserOption](ctx)

	span := utils.StartAction(ctx, "api_admin_user_create",
		attribute.Int64("user_id", ctx.Doer.ID),
		attribute.Int("password_length", len(form.Password)),
		attribute.Int("password_min_length", setting.MinPasswordLength))
	defer utils.EndAction(ctx, span)

	u := &user_model.User{
		Name:               form.Username,
		FullName:           form.FullName,
		Email:              form.Email,
		Passwd:             form.Password,
		MustChangePassword: true,
		LoginType:          auth.Plain,
		LoginName:          form.LoginName,
	}
	if form.MustChangePassword != nil {
		u.MustChangePassword = *form.MustChangePassword
	}

	parseAuthSource(ctx, u, form.SourceID)
	if ctx.Written() {
		return
	}

	span.SetAttributes(attribute.Bool("login_type_is_plain", u.LoginType == auth.Plain))
	if u.LoginType == auth.Plain {
		if len(form.Password) < setting.MinPasswordLength {
			ctx.APIError(http.StatusBadRequest, "PasswordIsRequired")
			return
		}

		if !password.IsComplexEnough(form.Password) {
			ctx.APIError(http.StatusBadRequest, "PasswordComplexity")
			return
		}

		if err := password.IsPwned(ctx, form.Password); err != nil {
			if password.IsErrIsPwnedRequest(err) {
				log.Error(err.Error())
			}
			ctx.APIError(http.StatusBadRequest, "PasswordPwned")
			return
		}
	}

	overwriteDefault := &user_model.CreateUserOverwriteOptions{
		IsActive:     optional.Some(true),
		IsRestricted: optional.FromPtr(form.Restricted),
	}

	if form.Visibility != "" {
		visibility := api.VisibilityModes[form.Visibility]
		overwriteDefault.Visibility = &visibility
	}

	// Update the user creation timestamp. This can only be done after the user
	// record has been inserted into the database; the insert intself will always
	// set the creation timestamp to "now".
	if form.Created != nil {
		u.CreatedUnix = timeutil.TimeStamp(form.Created.Unix())
		u.UpdatedUnix = u.CreatedUnix
	}

	if err := user_model.AdminCreateUser(ctx, u, &user_model.Meta{}, overwriteDefault); err != nil {
		ctx.APIErrorAuto(err)
		return
	}

	if !user_model.IsEmailDomainAllowed(u.Email) {
		ctx.Resp.Header().Add("X-Gitea-Warning", fmt.Sprintf("the domain of user email %s conflicts with EMAIL_DOMAIN_ALLOWLIST or EMAIL_DOMAIN_BLOCKLIST", u.Email))
	}

	span.SetAttributes(attribute.Int64("created_user_id", u.ID))
	audit.Record(ctx, audit_model.UserCreate, u)

	log.Trace("Account created by admin (%s): %s", ctx.Doer.Name, u.Name)

	// Send email notification.
	if form.SendNotify {
		mailer.SendRegisterNotifyMail(u)
	}
	ctx.JSON(http.StatusCreated, convert.ToUser(ctx, u, ctx.Doer))
}

// EditUser api for modifying a user's information
func EditUser(ctx *context.APIContext) {
	// swagger:operation PATCH /admin/users/{username} admin adminEditUser
	// ---
	// summary: Edit an existing user
	// consumes:
	// - application/json
	// produces:
	// - application/json
	// parameters:
	// - name: username
	//   in: path
	//   description: username of the user whose data is to be edited
	//   type: string
	//   required: true
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/EditUserOption"
	// responses:
	//   "200":
	//     "$ref": "#/responses/User"
	//   "400":
	//     "$ref": "#/responses/error"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "409":
	//     "$ref": "#/responses/error"
	//   "422":
	//     "$ref": "#/responses/validationError"

	form := web.GetForm[*api.EditUserOption](ctx)
	before := *ctx.ContextUser
	span := utils.StartAction(ctx, "api_admin_user_edit",
		attribute.Int64("user_id", before.ID),
		attribute.Int64("admin_user_id", ctx.Doer.ID),
		attribute.Bool("target_is_doer", before.ID == ctx.Doer.ID),
		attribute.Bool("user_was_admin", before.IsAdmin),
		attribute.Bool("user_was_active", before.IsActive),
		attribute.Bool("requested_password_change", form.Password != ""))
	defer utils.EndAction(ctx, span)
	if form.Admin != nil {
		span.SetAttributes(attribute.Bool("requested_is_admin", *form.Admin))
	}
	if form.Active != nil {
		span.SetAttributes(attribute.Bool("requested_is_active", *form.Active))
	}
	if form.ProhibitLogin != nil {
		span.SetAttributes(attribute.Bool("user_prohibit_login_requested", *form.ProhibitLogin))
	}

	var userType optional.Option[user_model.UserType]
	if form.Type != "" && form.Type != convert.UserTypeToString(ctx.ContextUser.Type) {
		newType, err := convert.UserTypeFromString(form.Type)
		if err != nil {
			ctx.APIErrorAuto(err)
			return
		}
		userType = optional.Some(newType)
	}

	authOpts := &user_service.UpdateAuthOptions{
		LoginSource:        optional.FromNonDefault(form.SourceID),
		LoginName:          optional.FromPtr(form.LoginName),
		Password:           optional.FromNonDefault(form.Password),
		MustChangePassword: optional.FromPtr(form.MustChangePassword),
		ProhibitLogin:      optional.FromPtr(form.ProhibitLogin),
	}
	if userType.Value() == user_model.UserTypeBot && (authOpts.Password.Has() || authOpts.LoginSource.Value() != 0 || authOpts.LoginName.Value() != "") {
		ctx.APIError(http.StatusBadRequest, "a bot account cannot have a password or authentication source")
		return
	}
	if err := user_service.UpdateAuth(ctx, ctx.ContextUser, authOpts); err != nil {
		switch {
		case errors.Is(err, password.ErrMinLength):
			ctx.APIError(http.StatusBadRequest, fmt.Sprintf("password must be at least %d characters", setting.MinPasswordLength))
		case errors.Is(err, password.ErrComplexity):
			ctx.APIError(http.StatusBadRequest, err.Error())
		case errors.Is(err, password.ErrIsPwned), password.IsErrIsPwnedRequest(err):
			ctx.APIError(http.StatusBadRequest, err.Error())
		default:
			ctx.APIErrorAuto(err)
		}
		return
	}

	if form.Email != nil {
		if err := user_service.ReplacePrimaryEmailAddress(ctx, ctx.ContextUser, *form.Email); err != nil {
			ctx.APIErrorAuto(err)
			return
		}
	}

	opts := &user_service.UpdateOptions{
		FullName:                optional.FromPtr(form.FullName),
		Website:                 optional.FromPtr(form.Website),
		Location:                optional.FromPtr(form.Location),
		Description:             optional.FromPtr(form.Description),
		IsActive:                optional.FromPtr(form.Active),
		IsAdmin:                 user_service.UpdateOptionFieldFromPtr(form.Admin),
		Visibility:              optional.FromMapLookup(api.VisibilityModes, form.Visibility),
		AllowGitHook:            optional.FromPtr(form.AllowGitHook),
		AllowImportLocal:        optional.FromPtr(form.AllowImportLocal),
		MaxRepoCreation:         optional.FromPtr(form.MaxRepoCreation),
		AllowCreateOrganization: optional.FromPtr(form.AllowCreateOrganization),
		IsRestricted:            optional.FromPtr(form.Restricted),
		UserType:                userType,
	}

	if err := user_service.UpdateUser(ctx, ctx.ContextUser, opts); err != nil {
		if user_model.IsErrDeleteLastAdminUser(err) {
			ctx.APIError(http.StatusBadRequest, err.Error())
		} else {
			ctx.APIErrorAuto(err)
		}
		return
	}

	if stored, err := user_model.GetUserByID(ctx, before.ID); err == nil {
		unasked := 0
		if form.Admin == nil && stored.IsAdmin != before.IsAdmin {
			unasked++
		}
		if form.Active == nil && stored.IsActive != before.IsActive {
			unasked++
		}
		if form.Restricted == nil && stored.IsRestricted != before.IsRestricted {
			unasked++
		}
		if form.ProhibitLogin == nil && stored.ProhibitLogin != before.ProhibitLogin {
			unasked++
		}
		if form.AllowCreateOrganization == nil && stored.AllowCreateOrganization != before.AllowCreateOrganization {
			unasked++
		}
		admins, _ := db.GetEngine(ctx).Where("is_admin = ?", true).Count(new(user_model.User))
		span.SetAttributes(attribute.Bool("stored_is_admin", stored.IsAdmin), attribute.Bool("stored_is_active", stored.IsActive),
			attribute.Bool("user_prohibit_login_after", stored.ProhibitLogin), attribute.Int64("admins_remaining", admins),
			attribute.Int("user_fields_changed_unasked", unasked))
	}

	log.Trace("Account profile updated by admin (%s): %s", ctx.Doer.Name, ctx.ContextUser.Name)

	ctx.JSON(http.StatusOK, convert.ToUser(ctx, ctx.ContextUser, ctx.Doer))
}

// DeleteUser api for deleting a user
func DeleteUser(ctx *context.APIContext) {
	// swagger:operation DELETE /admin/users/{username} admin adminDeleteUser
	// ---
	// summary: Delete a user
	// produces:
	// - application/json
	// parameters:
	// - name: username
	//   in: path
	//   description: username of the user to delete
	//   type: string
	//   required: true
	// - name: purge
	//   in: query
	//   description: purge the user from the system completely
	//   type: boolean
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "422":
	//     "$ref": "#/responses/validationError"

	span := utils.StartAction(ctx, "api_admin_user_delete",
		attribute.Int64("user_id", ctx.Doer.ID),
		attribute.Int64("target_user_id", ctx.ContextUser.ID),
		attribute.Bool("target_is_organization", ctx.ContextUser.IsOrganization()),
		attribute.Bool("target_is_doer", ctx.ContextUser.ID == ctx.Doer.ID),
		attribute.Bool("purge", ctx.FormBool("purge")))
	defer utils.EndAction(ctx, span)

	if ctx.ContextUser.IsOrganization() {
		ctx.APIError(http.StatusUnprocessableEntity, "target is an organization but not user")
		return
	}

	// admin should not delete themself
	if ctx.ContextUser.ID == ctx.Doer.ID {
		ctx.APIError(http.StatusUnprocessableEntity, "you cannot delete yourself")
		return
	}

	if err := user_service.DeleteUser(ctx, ctx.ContextUser, ctx.FormBool("purge")); err != nil {
		if repo_model.IsErrUserOwnRepos(err) ||
			org_model.IsErrUserHasOrgs(err) ||
			packages_model.IsErrUserOwnPackages(err) ||
			user_model.IsErrDeleteLastAdminUser(err) {
			ctx.APIError(http.StatusUnprocessableEntity, err.Error())
		} else {
			ctx.APIErrorInternal(err)
		}
		return
	}
	log.Trace("Account deleted by admin(%s): %s", ctx.Doer.Name, ctx.ContextUser.Name)

	ctx.Status(http.StatusNoContent)
}

// CreatePublicKey api for creating a public key to a user
func CreatePublicKey(ctx *context.APIContext) {
	// swagger:operation POST /admin/users/{username}/keys admin adminCreatePublicKey
	// ---
	// summary: Add a public key on behalf of a user
	// consumes:
	// - application/json
	// produces:
	// - application/json
	// parameters:
	// - name: username
	//   in: path
	//   description: username of the user who is to receive a public key
	//   type: string
	//   required: true
	// - name: key
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/CreateKeyOption"
	// responses:
	//   "201":
	//     "$ref": "#/responses/PublicKey"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "422":
	//     "$ref": "#/responses/validationError"

	form := web.GetForm[*api.CreateKeyOption](ctx)

	user.CreateUserPublicKey(ctx, *form, ctx.ContextUser.ID)
}

// DeleteUserPublicKey api for deleting a user's public key
func DeleteUserPublicKey(ctx *context.APIContext) {
	keyID := ctx.PathParamInt64("id")
	span := utils.StartAction(ctx, "api_key_change",
		attribute.Int64("user_id", ctx.Doer.ID),
		attribute.Bool("doer_is_site_admin", ctx.Doer.IsAdmin),
		attribute.String("key_kind", "ssh"),
		attribute.String("key_action", "delete"),
		attribute.Int64("key_id", keyID),
		attribute.Int64("key_owner_requested", ctx.ContextUser.ID),
		attribute.Bool("key_management_disabled", false))
	defer utils.EndAction(ctx, span)
	if before, err := asymkey_model.GetPublicKeyByID(ctx, keyID); err == nil {
		span.SetAttributes(attribute.Bool("key_existed_before", true), attribute.Int64("key_owner_before", before.OwnerID))
	} else {
		span.SetAttributes(attribute.Bool("key_existed_before", false))
	}
	// swagger:operation DELETE /admin/users/{username}/keys/{id} admin adminDeleteUserPublicKey
	// ---
	// summary: Delete a user's public key
	// produces:
	// - application/json
	// parameters:
	// - name: username
	//   in: path
	//   description: username of the user whose public key is to be deleted
	//   type: string
	//   required: true
	// - name: id
	//   in: path
	//   description: id of the key to delete
	//   type: integer
	//   format: int64
	//   required: true
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"

	if err := asymkey_service.DeletePublicKey(ctx, ctx.ContextUser, ctx.PathParamInt64("id")); err != nil {
		if asymkey_model.IsErrKeyNotExist(err) {
			ctx.APIErrorNotFound()
		} else if asymkey_model.IsErrKeyAccessDenied(err) {
			ctx.APIError(http.StatusForbidden, "You do not have access to this key")
		} else {
			ctx.APIErrorInternal(err)
		}
		return
	}
	if rowsAfter, err := db.GetEngine(ctx).ID(keyID).Count(new(asymkey_model.PublicKey)); err == nil {
		span.SetAttributes(attribute.Int64("key_rows_after", rowsAfter))
	}
	log.Trace("Key deleted by admin(%s): %s", ctx.Doer.Name, ctx.ContextUser.Name)

	ctx.Status(http.StatusNoContent)
}

// SearchUsers API for getting information of the users according the filter conditions
func SearchUsers(ctx *context.APIContext) {
	// swagger:operation GET /admin/users admin adminSearchUsers
	// ---
	// summary: Search users according filter conditions
	// produces:
	// - application/json
	// parameters:
	// - name: source_id
	//   in: query
	//   description: ID of the user's login source to search for
	//   type: integer
	//   format: int64
	// - name: login_name
	//   in: query
	//   description: identifier of the user, provided by the external authenticator
	//   type: string
	// - name: page
	//   in: query
	//   description: page number of results to return (1-based)
	//   type: integer
	// - name: limit
	//   in: query
	//   description: page size of results
	//   type: integer
	// - name: sort
	//   in: query
	//   description: sort users by attribute. Supported values are
	//                "name", "created", "updated" and "id".
	//                Default is "name"
	//   type: string
	// - name: order
	//   in: query
	//   description: sort order, either "asc" (ascending) or "desc" (descending).
	//                Default is "asc", ignored if "sort" is not specified.
	//   type: string
	// - name: q
	//   in: query
	//   description: search term (username, full name, email)
	//   type: string
	// - name: visibility
	//   in: query
	//   description: visibility filter. Supported values are
	//                "public", "limited" and "private".
	//   type: string
	// - name: is_active
	//   in: query
	//   description: filter active users
	//   type: boolean
	// - name: is_admin
	//   in: query
	//   description: filter admin users
	//   type: boolean
	// - name: is_restricted
	//   in: query
	//   description: filter restricted users
	//   type: boolean
	// - name: is_2fa_enabled
	//   in: query
	//   description: filter 2FA enabled users
	//   type: boolean
	// - name: is_prohibit_login
	//   in: query
	//   description: filter login prohibited users
	//   type: boolean
	// responses:
	//   "200":
	//     "$ref": "#/responses/UserList"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "422":
	//     "$ref": "#/responses/validationError"

	span := utils.StartAction(ctx, "api_admin_user_search",
		attribute.Int64("user_id", ctx.Doer.ID),
		attribute.String("filter_is_admin_requested", ctx.FormString("is_admin")),
		attribute.String("filter_is_active_requested", ctx.FormString("is_active")),
		attribute.String("filter_is_restricted_requested", ctx.FormString("is_restricted")),
		attribute.String("filter_is_prohibit_login_requested", ctx.FormString("is_prohibit_login")),
		attribute.String("filter_visibility_requested", ctx.FormString("visibility")),
		attribute.Int64("filter_source_id_requested", ctx.FormInt64("source_id")))
	defer utils.EndAction(ctx, span)
	listOptions := utils.GetListOptions(ctx)

	orderBy, ok := utils.ResolveSortOrder(ctx, user_model.AdminUserOrderByMap, db.SearchOrderByAlphabetically)
	if !ok {
		return
	}

	var visible []api.VisibleType
	visibilityParam := ctx.FormString("visibility")
	if visibility, ok := api.VisibilityModes[api.VisibilityString(visibilityParam)]; ok {
		visible = []api.VisibleType{visibility}
	} else if visibilityParam != "" {
		ctx.APIError(http.StatusUnprocessableEntity, "invalid visibility")
		return
	}

	searchOpts := user_model.SearchUserOptions{
		Actor:         ctx.Doer,
		Types:         user_model.AdminListedUserTypes,
		LoginName:     ctx.FormTrim("login_name"),
		SourceID:      ctx.FormInt64("source_id"),
		Keyword:       ctx.FormTrim("q"),
		Visible:       visible,
		OrderBy:       orderBy,
		ListOptions:   listOptions,
		SearchByEmail: true,
	}

	if ctx.FormString("is_active") != "" {
		searchOpts.IsActive = optional.Some(ctx.FormBool("is_active"))
	}
	if ctx.FormString("is_admin") != "" {
		searchOpts.IsAdmin = optional.Some(ctx.FormBool("is_admin"))
	}
	if ctx.FormString("is_restricted") != "" {
		searchOpts.IsRestricted = optional.Some(ctx.FormBool("is_restricted"))
	}
	if ctx.FormString("is_2fa_enabled") != "" {
		searchOpts.IsTwoFactorEnabled = optional.Some(ctx.FormBool("is_2fa_enabled"))
	}
	if ctx.FormString("is_prohibit_login") != "" {
		searchOpts.IsProhibitLogin = optional.Some(ctx.FormBool("is_prohibit_login"))
	}

	users, maxResults, err := user_model.SearchUsers(ctx, searchOpts)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	results := make([]*api.User, len(users))
	for i := range users {
		results[i] = convert.ToUser(ctx, users[i], ctx.Doer)
	}
	violating := 0
	for _, u := range users {
		if (ctx.FormString("is_admin") != "" && u.IsAdmin != ctx.FormBool("is_admin")) ||
			(ctx.FormString("is_active") != "" && u.IsActive != ctx.FormBool("is_active")) ||
			(ctx.FormString("is_restricted") != "" && u.IsRestricted != ctx.FormBool("is_restricted")) ||
			(ctx.FormString("is_prohibit_login") != "" && u.ProhibitLogin != ctx.FormBool("is_prohibit_login")) ||
			(ctx.FormInt64("source_id") != 0 && u.LoginSource != ctx.FormInt64("source_id")) ||
			u.IsOrganization() {
			violating++
		}
	}
	span.SetAttributes(attribute.Int("users_listed", len(users)), attribute.Int64("users_total", maxResults),
		attribute.Int("users_listed_violating_filter", violating))

	ctx.SetLinkHeader(maxResults, listOptions.PageSize)
	ctx.SetTotalCountHeader(maxResults)
	ctx.JSON(http.StatusOK, &results)
}

// RenameUser api for renaming a user
func RenameUser(ctx *context.APIContext) {
	// swagger:operation POST /admin/users/{username}/rename admin adminRenameUser
	// ---
	// summary: Rename a user
	// produces:
	// - application/json
	// parameters:
	// - name: username
	//   in: path
	//   description: current username of the user
	//   type: string
	//   required: true
	// - name: body
	//   in: body
	//   required: true
	//   schema:
	//     "$ref": "#/definitions/RenameUserOption"
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "422":
	//     "$ref": "#/responses/validationError"

	if ctx.ContextUser.IsOrganization() {
		ctx.APIError(http.StatusUnprocessableEntity, "target is an organization but not user")
		return
	}

	newName := web.GetForm[*api.RenameUserOption](ctx).NewName

	// Check if username has been changed
	if err := user_service.RenameUser(ctx, ctx.ContextUser, newName, ctx.Doer); err != nil {
		if user_model.IsErrUserAlreadyExist(err) || db.IsErrNameReserved(err) || db.IsErrNamePatternNotAllowed(err) || db.IsErrNameCharsNotAllowed(err) {
			ctx.APIError(http.StatusUnprocessableEntity, err.Error())
		} else {
			ctx.APIErrorInternal(err)
		}
		return
	}
	ctx.Status(http.StatusNoContent)
}
