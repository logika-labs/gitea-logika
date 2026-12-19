// Copyright 2015 The Gogs Authors. All rights reserved.
// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package admin

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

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
	"gitea.dev/modules/util"
	"gitea.dev/modules/web"
	"gitea.dev/routers/api/v1/user"
	"gitea.dev/routers/api/v1/utils"
	asymkey_service "gitea.dev/services/asymkey"
	"gitea.dev/services/audit"
	"gitea.dev/services/context"
	"gitea.dev/services/convert"
	"gitea.dev/services/mailer"
	user_service "gitea.dev/services/user"

	"go.opentelemetry.io/otel/attribute"
)

func parseAuthSource(ctx *context.APIContext, u *user_model.User, sourceID int64) {
	if sourceID == 0 {
		return
	}

	source, err := auth.GetSourceByID(ctx, sourceID)
	if err != nil {
		if auth.IsErrSourceNotExist(err) {
			utils.CurrentAPISpan(ctx).Outcome("refused_auth_source_not_found")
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
	span := utils.StartAPISpan(ctx, "api_admin_create_user")
	defer span.End()

	form := web.GetForm[*api.CreateUserOption](ctx)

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
		span.LogAPIAttrs(attribute.Bool("must_change_password_requested", *form.MustChangePassword))
	}
	if form.Restricted != nil {
		span.LogAPIAttrs(attribute.Bool("restricted_requested", *form.Restricted))
	}
	span.LogAPIAttrs(attribute.Int64("password_length", int64(len(form.Password))), attribute.Int64("password_min_length", int64(setting.MinPasswordLength)),
		attribute.String("user_visibility_requested", string(form.Visibility)), attribute.Int64("auth_source_id_requested", form.SourceID))

	parseAuthSource(ctx, u, form.SourceID)
	if ctx.Written() {
		return
	}

	span.LogAPIAttrs(attribute.Bool("login_type_plain", u.LoginType == auth.Plain))
	if u.LoginType == auth.Plain {
		if len(form.Password) < setting.MinPasswordLength {
			span.Outcome("refused_password_too_short")
			ctx.APIError(http.StatusBadRequest, "PasswordIsRequired")
			return
		}

		if !password.IsComplexEnough(form.Password) {
			span.Outcome("refused_password_complexity")
			ctx.APIError(http.StatusBadRequest, "PasswordComplexity")
			return
		}

		if err := password.IsPwned(ctx, form.Password); err != nil {
			if password.IsErrIsPwnedRequest(err) {
				log.Error(err.Error())
				span.Fail(err) // the breach check itself failed, yet the client is told its password is pwned
			}
			span.Outcome("refused_password_pwned")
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

	audit.Record(ctx, audit_model.UserCreate, u)
	if stored := logUserAfter(ctx, span, u.ID); stored != nil {
		span.LogAPIAttrs(attribute.Int64("user_login_source_after", stored.LoginSource))
	}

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
	span := utils.StartAPISpan(ctx, "api_admin_edit_user")
	defer span.End()

	form := web.GetForm[*api.EditUserOption](ctx)
	before := ctx.ContextUser
	span.LogAPIAttrs(attribute.Int64("user_id", before.ID), attribute.Bool("user_is_admin_before", before.IsAdmin), attribute.Bool("user_is_active_before", before.IsActive),
		attribute.Bool("restricted_before", before.IsRestricted), attribute.Bool("prohibit_login_before", before.ProhibitLogin),
		attribute.Bool("must_change_password_before", before.MustChangePassword), attribute.String("user_visibility_before", before.Visibility.String()))
	for k, v := range map[string]*bool{"user_is_admin_requested": form.Admin, "user_is_active_requested": form.Active, "restricted_requested": form.Restricted,
		"prohibit_login_requested": form.ProhibitLogin, "must_change_password_requested": form.MustChangePassword} {
		if v != nil {
			span.LogAPIAttrs(attribute.Bool(k, *v))
		}
	}
	if form.Visibility != "" {
		span.LogAPIAttrs(attribute.String("user_visibility_requested", string(form.Visibility)))
	}
	span.LogAPIAttrs(attribute.String("user_type_before", before.Type.DisplayName()))
	if form.Type != "" {
		span.LogAPIAttrs(attribute.String("user_type_requested", util.Iif(form.Type == api.UserTypeStringUser || form.Type == api.UserTypeStringBot, string(form.Type), "other")))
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
			span.Outcome("refused_last_admin")
			ctx.APIError(http.StatusBadRequest, err.Error())
		} else {
			ctx.APIErrorAuto(err)
		}
		return
	}

	log.Trace("Account profile updated by admin (%s): %s", ctx.Doer.Name, ctx.ContextUser.Name)
	logUserAfter(ctx, span, ctx.ContextUser.ID)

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
	span := utils.StartAPISpan(ctx, "api_admin_delete_user")
	defer span.End()

	span.LogAPIAttrs(attribute.Int64("user_id", ctx.ContextUser.ID), attribute.Int64("user_type", int64(ctx.ContextUser.Type)),
		attribute.Bool("user_is_admin_before", ctx.ContextUser.IsAdmin), attribute.Bool("purge_requested", ctx.FormBool("purge")))
	if ctx.ContextUser.IsOrganization() {
		span.Outcome("refused_target_is_org")
		ctx.APIError(http.StatusUnprocessableEntity, "target is an organization but not user")
		return
	}

	// admin should not delete themself
	if ctx.ContextUser.ID == ctx.Doer.ID {
		span.Outcome("refused_self")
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
	_, err := user_model.GetUserByID(ctx, ctx.ContextUser.ID)
	if err != nil && !user_model.IsErrUserNotExist(err) {
		span.Fail(err)
	}
	span.LogAPIAttrs(attribute.Bool("user_exists_after", err == nil))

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
	span := utils.StartAPISpan(ctx, "api_admin_create_public_key")
	defer span.End()

	form := web.GetForm[*api.CreateKeyOption](ctx)

	user.CreateUserPublicKey(ctx, *form, ctx.ContextUser.ID)
}

// DeleteUserPublicKey api for deleting a user's public key
func DeleteUserPublicKey(ctx *context.APIContext) {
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
	span := utils.StartAPISpan(ctx, "api_admin_delete_user_public_key")
	defer span.End()

	span.LogAPIAttrs(attribute.Int64("user_id", ctx.ContextUser.ID), attribute.Int64("key_id", ctx.PathParamInt64("id")))
	if key, err := asymkey_model.GetPublicKeyByID(ctx, ctx.PathParamInt64("id")); err == nil {
		span.LogAPIAttrs(attribute.Int64("key_owner_id", key.OwnerID))
	} else if !asymkey_model.IsErrKeyNotExist(err) {
		span.Fail(err)
	}
	if err := asymkey_service.DeletePublicKey(ctx, ctx.ContextUser, ctx.PathParamInt64("id")); err != nil {
		if asymkey_model.IsErrKeyNotExist(err) {
			ctx.APIErrorNotFound()
		} else if asymkey_model.IsErrKeyAccessDenied(err) {
			span.Outcome("refused_key_of_other_user")
			ctx.APIError(http.StatusForbidden, "You do not have access to this key")
		} else {
			ctx.APIErrorInternal(err)
		}
		return
	}
	log.Trace("Key deleted by admin(%s): %s", ctx.Doer.Name, ctx.ContextUser.Name)
	if _, err := asymkey_model.GetPublicKeyByID(ctx, ctx.PathParamInt64("id")); err != nil && !asymkey_model.IsErrKeyNotExist(err) {
		span.Fail(err)
	} else {
		span.LogAPIAttrs(attribute.Bool("key_exists_after", err == nil))
	}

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
	span := utils.StartAPISpan(ctx, "api_read", attribute.String("api_operation", "admin.SearchUsers"))
	defer span.End()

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

	logAdminUserSearch(ctx, listOptions, users, maxResults, &searchOpts)
	results := make([]*api.User, len(users))
	for i := range users {
		results[i] = convert.ToUser(ctx, users[i], ctx.Doer)
	}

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
	span := utils.StartAPISpan(ctx, "api_admin_rename_user")
	defer span.End()

	span.LogAPIAttrs(attribute.Int64("user_id", ctx.ContextUser.ID), attribute.Int64("user_type", int64(ctx.ContextUser.Type)))
	if ctx.ContextUser.IsOrganization() {
		span.Outcome("refused_target_is_org")
		ctx.APIError(http.StatusUnprocessableEntity, "target is an organization but not user")
		return
	}

	newName := web.GetForm[*api.RenameUserOption](ctx).NewName
	span.LogAPIAttrs(attribute.Bool("user_name_requested_equals_before", strings.EqualFold(newName, ctx.ContextUser.Name)))

	// Check if username has been changed
	if err := user_service.RenameUser(ctx, ctx.ContextUser, newName, ctx.Doer); err != nil {
		if user_model.IsErrUserAlreadyExist(err) || db.IsErrNameReserved(err) || db.IsErrNamePatternNotAllowed(err) || db.IsErrNameCharsNotAllowed(err) {
			ctx.APIError(http.StatusUnprocessableEntity, err.Error())
		} else {
			ctx.APIErrorInternal(err)
		}
		return
	}
	if stored, err := user_model.GetUserByID(ctx, ctx.ContextUser.ID); err != nil {
		span.Fail(err)
	} else {
		span.LogAPIAttrs(attribute.Bool("user_name_matches_requested_after", stored.LowerName == strings.ToLower(newName)))
	}
	ctx.Status(http.StatusNoContent)
}

// logUserAfter reads the account back as stored after the change.
func logUserAfter(ctx *context.APIContext, span *utils.APISpan, userID int64) *user_model.User {
	u, err := user_model.GetUserByID(ctx, userID)
	if err != nil {
		span.Fail(err)
		return nil
	}
	span.LogAPIAttrs(attribute.Int64("user_id", u.ID), attribute.Bool("user_is_admin_after", u.IsAdmin), attribute.Bool("user_is_active_after", u.IsActive),
		attribute.Bool("restricted_after", u.IsRestricted), attribute.Bool("prohibit_login_after", u.ProhibitLogin),
		attribute.Bool("must_change_password_after", u.MustChangePassword), attribute.String("user_visibility_after", u.Visibility.String()),
		attribute.Int64("user_type", int64(u.Type)))
	return u
}

// logAdminUserSearch logs the filters given beside how many listed accounts don't fit them, judged row by row.
func logAdminUserSearch(ctx *context.APIContext, listOptions db.ListOptions, users []*user_model.User, total int64, opts *user_model.SearchUserOptions) {
	var filters []string
	for _, name := range []string{"login_name", "source_id", "q", "visibility", "is_active", "is_admin", "is_restricted", "is_2fa_enabled", "is_prohibit_login", "sort"} {
		if ctx.FormString(name) != "" {
			filters = append(filters, name)
		}
	}
	outside := 0
	for _, u := range users {
		fits := slices.Contains(user_model.AdminListedUserTypes, u.Type) &&
			(opts.LoginName == "" || u.LoginName == opts.LoginName) &&
			(opts.SourceID == 0 || u.LoginSource == opts.SourceID) &&
			(len(opts.Visible) == 0 || slices.Contains(opts.Visible, u.Visibility)) &&
			(!opts.IsActive.Has() || u.IsActive == opts.IsActive.Value()) &&
			(!opts.IsAdmin.Has() || u.IsAdmin == opts.IsAdmin.Value()) &&
			(!opts.IsRestricted.Has() || u.IsRestricted == opts.IsRestricted.Value()) &&
			(!opts.IsProhibitLogin.Has() || u.ProhibitLogin == opts.IsProhibitLogin.Value())
		if !fits {
			outside++
		}
	}
	utils.LogListed(ctx, "admin.SearchUsers", listOptions, len(users), total,
		attribute.StringSlice("list_filters", filters), attribute.Int64("listed_outside_filter", int64(outside)))
}
