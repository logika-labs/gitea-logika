// Copyright 2014 The Gogs Authors. All rights reserved.
// Copyright 2020 The Gitea Authors.
// SPDX-License-Identifier: MIT

package admin

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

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
	"gitea.dev/modules/templates"
	"gitea.dev/modules/util"
	"gitea.dev/modules/web"
	"gitea.dev/routers/web/explore"
	user_setting "gitea.dev/routers/web/user/setting"
	"gitea.dev/routers/web/webop"
	"gitea.dev/services/audit"
	auth_service "gitea.dev/services/auth"
	"gitea.dev/services/context"
	"gitea.dev/services/convert"
	"gitea.dev/services/forms"
	"gitea.dev/services/mailer"
	org_service "gitea.dev/services/org"
	user_service "gitea.dev/services/user"

	"go.opentelemetry.io/otel/attribute"
)

const (
	tplUsers    templates.TplName = "admin/user/list"
	tplUserNew  templates.TplName = "admin/user/new"
	tplUserView templates.TplName = "admin/user/view"
	tplUserEdit templates.TplName = "admin/user/edit"
)

// UserSearchDefaultAdminSort is the default sort type for admin view
const UserSearchDefaultAdminSort = "alphabetically"

// Users show all the users
func Users(ctx *context.Context) {
	ctx.Data["Title"] = ctx.Tr("admin.users")
	ctx.Data["PageIsAdminUsers"] = true

	statusFilterKeys := []string{"is_active", "is_admin", "is_restricted", "is_2fa_enabled", "is_prohibit_login"}
	statusFilterMap := map[string]string{}
	for _, filterKey := range statusFilterKeys {
		paramKey := "status_filter[" + filterKey + "]"
		paramVal := ctx.FormString(paramKey)
		statusFilterMap[filterKey] = paramVal
	}

	sortType := ctx.FormString("sort", UserSearchDefaultAdminSort)

	types := user_model.AdminListedUserTypes
	userTypeFilter := api.UserTypeString(ctx.FormString("user_type"))
	ctx.Data["UserTypeFilter"] = ""
	if t, err := convert.UserTypeFromString(userTypeFilter); err == nil {
		types, ctx.Data["UserTypeFilter"] = []user_model.UserType{t}, userTypeFilter
	}

	ctx.PageData["adminUserListSearchForm"] = map[string]any{
		"StatusFilterMap": statusFilterMap,
		"SortType":        sortType,
	}

	explore.RenderUserSearch(ctx, user_model.SearchUserOptions{
		Actor: ctx.Doer,
		Types: types,
		ListOptions: db.ListOptions{
			PageSize: setting.UI.Admin.UserPagingNum,
		},
		SearchByEmail:      true,
		IsActive:           optional.ParseBool(statusFilterMap["is_active"]),
		IsAdmin:            optional.ParseBool(statusFilterMap["is_admin"]),
		IsRestricted:       optional.ParseBool(statusFilterMap["is_restricted"]),
		IsTwoFactorEnabled: optional.ParseBool(statusFilterMap["is_2fa_enabled"]),
		IsProhibitLogin:    optional.ParseBool(statusFilterMap["is_prohibit_login"]),
		OrderBy:            db.SearchOrderBy(sortType),
	}, tplUsers)
}

// NewUser render adding a new user page
func NewUser(ctx *context.Context) {
	ctx.Data["Title"] = ctx.Tr("admin.users.new_account")
	ctx.Data["PageIsAdminUsers"] = true
	ctx.Data["DefaultUserVisibilityMode"] = setting.Service.DefaultUserVisibilityMode
	ctx.Data["AllowedUserVisibilityModes"] = setting.Service.AllowedUserVisibilityModesSlice.ToVisibleTypeSlice()

	ctx.Data["login_type"] = "0-0"
	ctx.Data["user_type"] = api.UserTypeStringUser

	sources, err := db.Find[auth.Source](ctx, auth.FindSourcesOptions{
		IsActive: optional.Some(true),
	})
	if err != nil {
		ctx.ServerError("auth.Sources", err)
		return
	}
	ctx.Data["Sources"] = sources

	ctx.Data["CanSendEmail"] = setting.MailService != nil
	ctx.HTML(http.StatusOK, tplUserNew)
}

// NewUserPost response for adding a new user
func NewUserPost(ctx *context.Context) {
	form := web.GetForm[*forms.AdminCreateUserForm](ctx)
	op := webop.StartWebOp(ctx, "web_admin_user_create",
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin),
		attribute.String("requested_user_type", string(form.UserType)),
		attribute.Int64("password_length", int64(len(form.Password))),
		attribute.Int64("min_password_length", int64(setting.MinPasswordLength)),
	)
	defer op.End()
	ctx.Data["Title"] = ctx.Tr("admin.users.new_account")
	ctx.Data["PageIsAdminUsers"] = true
	ctx.Data["DefaultUserVisibilityMode"] = setting.Service.DefaultUserVisibilityMode
	ctx.Data["AllowedUserVisibilityModes"] = setting.Service.AllowedUserVisibilityModesSlice.ToVisibleTypeSlice()

	sources, err := db.Find[auth.Source](ctx, auth.FindSourcesOptions{
		IsActive: optional.Some(true),
	})
	if err != nil {
		op.Fail(err)
		ctx.ServerError("auth.Sources", err)
		return
	}
	ctx.Data["Sources"] = sources

	ctx.Data["CanSendEmail"] = setting.MailService != nil

	if ctx.HasError() {
		op.Outcome("refused_form_invalid")
		ctx.HTML(http.StatusOK, tplUserNew)
		return
	}

	u := &user_model.User{
		Name:      form.UserName,
		Email:     form.Email,
		Passwd:    form.Password,
		LoginType: auth.Plain,
	}

	overwriteDefault := &user_model.CreateUserOverwriteOptions{
		IsActive:   optional.Some(true),
		Visibility: &form.Visibility,
	}

	if form.UserType == api.UserTypeStringBot {
		u.Type = user_model.UserTypeBot
		u.Passwd = ""
	} else if len(form.LoginType) > 0 {
		fields := strings.Split(form.LoginType, "-")
		if len(fields) == 2 {
			lType, _ := strconv.ParseInt(fields[0], 10, 0)
			u.LoginType = auth.Type(lType)
			u.LoginSource, _ = strconv.ParseInt(fields[1], 10, 64)
			u.LoginName = form.LoginName
		}
	}
	op.SetWebAttrs(attribute.Int64("user_login_type", int64(u.LoginType)), attribute.Int64("user_type", int64(u.Type)))
	if !u.IsTypeBot() && (u.LoginType == auth.NoType || u.LoginType == auth.Plain) {
		if len(form.Password) < setting.MinPasswordLength {
			op.Outcome("refused_password_too_short")
			ctx.Data["Err_Password"] = true
			ctx.RenderWithErrDeprecated(ctx.Tr("auth.password_too_short", setting.MinPasswordLength), tplUserNew, &form)
			return
		}
		if !password.IsComplexEnough(form.Password) {
			op.Outcome("refused_password_complexity")
			ctx.Data["Err_Password"] = true
			ctx.RenderWithErrDeprecated(password.BuildComplexityError(ctx.Locale), tplUserNew, &form)
			return
		}
		if err := password.IsPwned(ctx, form.Password); err != nil {
			op.Outcome("refused_password_pwned")
			ctx.Data["Err_Password"] = true
			errMsg := ctx.Tr("auth.password_pwned", "https://haveibeenpwned.com/Passwords")
			if password.IsErrIsPwnedRequest(err) {
				op.Fail(err)
				log.Error(err.Error())
				errMsg = ctx.Tr("auth.password_pwned_err")
			}
			ctx.RenderWithErrDeprecated(errMsg, tplUserNew, &form)
			return
		}
		u.MustChangePassword = form.MustChangePassword
	}

	if err := user_model.AdminCreateUser(ctx, u, &user_model.Meta{}, overwriteDefault); err != nil {
		adminUserWriteRefusal(op, err)
		var errNameReserved db.ErrNameReserved
		var errNamePatternNotAllowed db.ErrNamePatternNotAllowed
		var errNameCharsNotAllowed db.ErrNameCharsNotAllowed
		var errEmailInvalid user_model.ErrEmailInvalid
		switch {
		case user_model.IsErrUserAlreadyExist(err):
			ctx.Data["Err_UserName"] = true
			ctx.RenderWithErrDeprecated(ctx.Tr("form.username_been_taken"), tplUserNew, &form)
		case user_model.IsErrEmailAlreadyUsed(err):
			ctx.Data["Err_Email"] = true
			ctx.RenderWithErrDeprecated(ctx.Tr("form.email_been_used"), tplUserNew, &form)
		case errors.As(err, &errEmailInvalid):
			ctx.Data["Err_Email"] = true
			ctx.RenderWithErrDeprecated(ctx.Tr("form.email_invalid"), tplUserNew, &form)
		case errors.As(err, &errNameReserved):
			ctx.Data["Err_UserName"] = true
			ctx.RenderWithErrDeprecated(ctx.Tr("user.form.name_reserved", errNameReserved.Name), tplUserNew, &form)
		case errors.As(err, &errNamePatternNotAllowed):
			ctx.Data["Err_UserName"] = true
			ctx.RenderWithErrDeprecated(ctx.Tr("user.form.name_pattern_not_allowed", errNamePatternNotAllowed.Pattern), tplUserNew, &form)
		case errors.As(err, &errNameCharsNotAllowed):
			ctx.Data["Err_UserName"] = true
			ctx.RenderWithErrDeprecated(ctx.Tr("user.form.name_chars_not_allowed", errNameCharsNotAllowed.Name), tplUserNew, &form)
		default:
			ctx.ServerError("CreateUser", err)
		}
		return
	}

	op.SetWebAttrs(attribute.Int64("user_id", u.ID))
	if stored, err := user_model.GetUserByID(ctx, u.ID); err != nil {
		op.Error(err)
	} else {
		op.SetWebAttrs(attribute.Bool("user_is_admin_after", stored.IsAdmin), attribute.Bool("user_is_active_after", stored.IsActive), attribute.Bool("user_password_set_after", stored.IsPasswordSet()))
	}
	op.Outcome("created")
	if !user_model.IsEmailDomainAllowed(u.Email) {
		ctx.Flash.Warning(ctx.Tr("form.email_domain_is_not_allowed", u.Email))
	}

	audit.Record(ctx, audit_model.UserCreate, u)

	log.Trace("Account created by admin (%s): %s", ctx.Doer.Name, u.Name)

	// Send email notification.
	if form.SendNotify {
		mailer.SendRegisterNotifyMail(u)
	}

	ctx.Flash.Success(ctx.Tr("admin.users.new_success", u.Name))
	ctx.Redirect(setting.AppSubURL + "/-/admin/users/" + strconv.FormatInt(u.ID, 10))
}

func prepareUserInfo(ctx *context.Context) *user_model.User {
	u, err := user_model.GetUserByID(ctx, ctx.PathParamInt64("userid"))
	if err != nil {
		if user_model.IsErrUserNotExist(err) {
			ctx.Redirect(setting.AppSubURL + "/-/admin/users")
		} else {
			ctx.ServerError("GetUserByID", err)
		}
		return nil
	}
	ctx.Data["User"] = u

	if u.LoginSource > 0 {
		ctx.Data["LoginSource"], err = auth.GetSourceByID(ctx, u.LoginSource)
		if err != nil {
			ctx.ServerError("auth.GetSourceByID", err)
			return nil
		}
	} else {
		ctx.Data["LoginSource"] = &auth.Source{}
	}

	sources, err := db.Find[auth.Source](ctx, auth.FindSourcesOptions{})
	if err != nil {
		ctx.ServerError("auth.Sources", err)
		return nil
	}
	ctx.Data["Sources"] = sources

	hasTOTP, err := auth.HasTwoFactorByUID(ctx, u.ID)
	if err != nil {
		ctx.ServerError("auth.HasTwoFactorByUID", err)
		return nil
	}
	hasWebAuthn, err := auth.HasWebAuthnRegistrationsByUID(ctx, u.ID)
	if err != nil {
		ctx.ServerError("auth.HasWebAuthnRegistrationsByUID", err)
		return nil
	}
	ctx.Data["TwoFactorEnabled"] = hasTOTP || hasWebAuthn
	ctx.Data["CanConvertUserType"] = user_service.CheckConvertUserType(u) == nil

	return u
}

func ViewUser(ctx *context.Context) {
	ctx.Data["Title"] = ctx.Tr("admin.users.details")
	ctx.Data["PageIsAdminUsers"] = true
	ctx.Data["DisableRegularOrgCreation"] = setting.Admin.DisableRegularOrgCreation
	ctx.Data["DisableMigrations"] = setting.Repository.DisableMigrations
	ctx.Data["AllowedUserVisibilityModes"] = setting.Service.AllowedUserVisibilityModesSlice.ToVisibleTypeSlice()

	u := prepareUserInfo(ctx)
	if ctx.Written() {
		return
	}

	repos, count, err := repo_model.SearchRepository(ctx, repo_model.SearchRepoOptions{
		ListOptions: db.ListOptionsAll,
		OwnerID:     u.ID,
		OrderBy:     db.SearchOrderByAlphabetically,
		Private:     true,
		Collaborate: optional.Some(false),
	})
	if err != nil {
		ctx.ServerError("SearchRepository", err)
		return
	}

	ctx.Data["Repos"] = repos
	ctx.Data["ReposTotal"] = int(count)

	emails, err := user_model.GetEmailAddresses(ctx, u.ID)
	if err != nil {
		ctx.ServerError("GetEmailAddresses", err)
		return
	}
	ctx.Data["Emails"] = emails
	ctx.Data["EmailsTotal"] = len(emails)

	ctx.Data["UserOrgs"], err = org_model.GetUserOrganizations(ctx, u.ID)
	if err != nil {
		ctx.ServerError("FindOrgs", err)
		return
	}

	if u.IsTypeBot() {
		ctx.Data["BotAccessTokens"] = user_setting.NewAccessTokensPanel(ctx, u, ctx.Link+"/access_tokens")
		if ctx.Written() {
			return
		}
	}

	ctx.HTML(http.StatusOK, tplUserView)
}

// getTargetBot loads the bot whose tokens an admin manages, other accounts manage their own
func getTargetBot(ctx *context.Context, op *webop.Op) *user_model.User {
	u, err := user_model.GetUserByID(ctx, ctx.PathParamInt64("userid"))
	if err != nil {
		if user_model.IsErrUserNotExist(err) {
			op.Outcome("refused_not_found")
		} else {
			op.Fail(err)
		}
		ctx.NotFoundOrServerError("GetUserByID", user_model.IsErrUserNotExist, err)
		return nil
	}
	op.SetWebAttrs(attribute.Int64("user_type", int64(u.Type)))
	if !u.IsTypeBot() {
		op.Outcome("refused_not_bot")
		ctx.JSONError(ctx.Tr("admin.users.bot_token_only"))
		return nil
	}
	return u
}

func startBotTokenOp(ctx *context.Context, action string) *webop.Op {
	return webop.StartWebOp(ctx, "web_admin_bot_token",
		attribute.String("bot_token_action", action),
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin),
		attribute.Int64("user_id", ctx.PathParamInt64("userid")),
	)
}

// the token write itself logs web_access_token_create or web_access_token_delete beneath this span
func NewBotTokenPost(ctx *context.Context) {
	op := startBotTokenOp(ctx, "create")
	defer op.End()
	if u := getTargetBot(ctx, op); u != nil {
		user_setting.CreateAccessToken(ctx, u)
		op.Outcome("delegated")
	}
}

func DeleteBotToken(ctx *context.Context) {
	op := startBotTokenOp(ctx, "delete")
	defer op.End()
	if u := getTargetBot(ctx, op); u != nil {
		user_setting.DeleteAccessToken(ctx, u)
		op.Outcome("delegated")
	}
}

func editUserCommon(ctx *context.Context) {
	ctx.Data["Title"] = ctx.Tr("admin.users.edit_account")
	ctx.Data["PageIsAdminUsers"] = true
	ctx.Data["DisableRegularOrgCreation"] = setting.Admin.DisableRegularOrgCreation
	ctx.Data["DisableMigrations"] = setting.Repository.DisableMigrations
	ctx.Data["DisableGitHooks"] = setting.DisableGitHooks
	ctx.Data["DisableImportLocal"] = !setting.ImportLocalPaths
	ctx.Data["AllowedUserVisibilityModes"] = setting.Service.AllowedUserVisibilityModesSlice.ToVisibleTypeSlice()
	ctx.Data["DisableGravatar"] = setting.Config().Picture.DisableGravatar.Value(ctx)
}

// EditUser show editing user page
func EditUser(ctx *context.Context) {
	editUserCommon(ctx)
	prepareUserInfo(ctx)
	if ctx.Written() {
		return
	}

	ctx.HTML(http.StatusOK, tplUserEdit)
}

// EditUserPost response for editing user
func EditUserPost(ctx *context.Context) {
	editUserCommon(ctx)
	u := prepareUserInfo(ctx)
	if ctx.Written() {
		return
	}

	form := web.GetForm[*forms.AdminEditUserForm](ctx)
	op := webop.StartWebOp(ctx, "web_admin_user_edit",
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin),
		attribute.Int64("user_id", u.ID),
		attribute.Bool("user_is_admin_before", u.IsAdmin),
		attribute.Int64("user_type", int64(u.Type)),
		attribute.String("requested_user_type", string(form.UserType)),
		attribute.Bool("requested_admin", form.Admin),
		attribute.Bool("requested_active", form.Active),
		attribute.Bool("requested_restricted", form.Restricted),
		attribute.Bool("requested_prohibit_login", form.ProhibitLogin),
		attribute.Bool("reset_two_factor_requested", form.Reset2FA),
		attribute.Int64("password_length", int64(len(form.Password))),
		attribute.Int64("min_password_length", int64(setting.MinPasswordLength)),
	)
	defer op.End()
	if ctx.HasError() {
		op.Outcome("refused_form_invalid")
		ctx.HTML(http.StatusOK, tplUserEdit)
		return
	}

	userLink := setting.AppSubURL + "/-/admin/users/" + url.PathEscape(ctx.PathParam("userid"))

	if form.UserName != "" {
		if err := user_service.RenameUser(ctx, u, form.UserName, ctx.Doer); err != nil {
			adminUserWriteRefusal(op, err)
			switch {
			case user_model.IsErrUserIsNotLocal(err):
				ctx.Data["Err_UserName"] = true
				ctx.RenderWithErrDeprecated(ctx.Tr("form.username_change_not_local_user"), tplUserEdit, &form)
			case user_model.IsErrUserAlreadyExist(err):
				ctx.Data["Err_UserName"] = true
				ctx.RenderWithErrDeprecated(ctx.Tr("form.username_been_taken"), tplUserEdit, &form)
			case db.IsErrNameReserved(err):
				ctx.Data["Err_UserName"] = true
				ctx.RenderWithErrDeprecated(ctx.Tr("user.form.name_reserved", form.UserName), tplUserEdit, &form)
			case db.IsErrNamePatternNotAllowed(err):
				ctx.Data["Err_UserName"] = true
				ctx.RenderWithErrDeprecated(ctx.Tr("user.form.name_pattern_not_allowed", form.UserName), tplUserEdit, &form)
			case db.IsErrNameCharsNotAllowed(err):
				ctx.Data["Err_UserName"] = true
				ctx.RenderWithErrDeprecated(ctx.Tr("user.form.name_chars_not_allowed", form.UserName), tplUserEdit, &form)
			default:
				ctx.ServerError("RenameUser", err)
			}
			return
		}
	}

	userType := u.Type
	if formUserType, err := convert.UserTypeFromString(form.UserType); err == nil {
		userType = formUserType
	}

	authOpts := &user_service.UpdateAuthOptions{}
	if !u.IsTypeBot() && userType != user_model.UserTypeBot { // the auth fields hidden for bots still submit their values
		authOpts.Password = optional.FromNonDefault(form.Password)
		authOpts.LoginName = optional.Some(form.LoginName)
		if fields := strings.Split(form.LoginType, "-"); len(fields) == 2 {
			authSource, _ := strconv.ParseInt(fields[1], 10, 64)
			authOpts.LoginSource = optional.Some(authSource)
		}
	}

	// skip self Prohibit Login
	if ctx.Doer.ID == u.ID {
		authOpts.ProhibitLogin = optional.Some(false)
	} else {
		authOpts.ProhibitLogin = optional.Some(form.ProhibitLogin)
	}

	if err := user_service.UpdateAuth(ctx, u, authOpts); err != nil {
		adminUserWriteRefusal(op, err)
		switch {
		case errors.Is(err, password.ErrMinLength):
			ctx.Data["Err_Password"] = true
			ctx.RenderWithErrDeprecated(ctx.Tr("auth.password_too_short", setting.MinPasswordLength), tplUserEdit, &form)
		case errors.Is(err, password.ErrComplexity):
			ctx.Data["Err_Password"] = true
			ctx.RenderWithErrDeprecated(password.BuildComplexityError(ctx.Locale), tplUserEdit, &form)
		case errors.Is(err, password.ErrIsPwned):
			ctx.Data["Err_Password"] = true
			ctx.RenderWithErrDeprecated(ctx.Tr("auth.password_pwned", "https://haveibeenpwned.com/Passwords"), tplUserEdit, &form)
		case password.IsErrIsPwnedRequest(err):
			ctx.Data["Err_Password"] = true
			ctx.RenderWithErrDeprecated(ctx.Tr("auth.password_pwned_err"), tplUserEdit, &form)
		case errors.Is(err, util.ErrInvalidArgument):
			ctx.Flash.Error(err.Error())
			ctx.Redirect(userLink)
		default:
			ctx.ServerError("UpdateUser", err)
		}
		return
	}

	if form.Email != "" {
		if err := user_service.ReplacePrimaryEmailAddress(ctx, u, form.Email); err != nil {
			adminUserWriteRefusal(op, err)
			switch {
			case user_model.IsErrEmailAlreadyUsed(err):
				ctx.Data["Err_Email"] = true
				ctx.RenderWithErrDeprecated(ctx.Tr("form.email_been_used"), tplUserEdit, &form)
			case errors.Is(err, util.ErrInvalidArgument):
				ctx.Data["Err_Email"] = true
				ctx.RenderWithErrDeprecated(ctx.Tr("form.email_invalid"), tplUserEdit, &form)
			default:
				ctx.ServerError("AddOrSetPrimaryEmailAddress", err)
			}
			return
		}
		if !user_model.IsEmailDomainAllowed(form.Email) {
			ctx.Flash.Warning(ctx.Tr("form.email_domain_is_not_allowed", form.Email))
		}
	}

	opts := &user_service.UpdateOptions{
		FullName:                optional.Some(form.FullName),
		Website:                 optional.Some(form.Website),
		Location:                optional.Some(form.Location),
		IsActive:                optional.Some(form.Active),
		IsAdmin:                 user_service.UpdateOptionFieldFromValue(form.Admin),
		AllowGitHook:            optional.Some(form.AllowGitHook),
		AllowImportLocal:        optional.Some(form.AllowImportLocal),
		MaxRepoCreation:         optional.Some(form.MaxRepoCreation),
		AllowCreateOrganization: optional.Some(form.AllowCreateOrganization),
		IsRestricted:            optional.Some(form.Restricted),
		Visibility:              optional.Some(form.Visibility),
		Language:                optional.Some(form.Language),
		UserType:                optional.Some(userType),
	}

	if err := user_service.UpdateUser(ctx, u, opts); err != nil {
		adminUserWriteRefusal(op, err)
		switch {
		case user_model.IsErrDeleteLastAdminUser(err):
			ctx.RenderWithErrDeprecated(ctx.Tr("auth.last_admin"), tplUserEdit, &form)
		case errors.Is(err, user_model.ErrBotCanNotBeAdmin):
			ctx.Flash.Error(ctx.Tr("admin.users.convert_type.admin_not_allowed"))
			ctx.Redirect(userLink)
		case errors.Is(err, util.ErrInvalidArgument):
			ctx.Flash.Error(err.Error())
			ctx.Redirect(userLink)
		default:
			ctx.ServerError("UpdateUser", err)
		}
		return
	}

	log.Trace("Account profile updated by admin (%s): %s", ctx.Doer.Name, u.Name)

	if form.Reset2FA {
		if _, _, err := auth.DisableTwoFactor(ctx, u.ID); err != nil {
			op.Fail(err)
			ctx.ServerError("auth.DisableTwoFactor", err)
			return
		}
	}
	if stored, err := user_model.GetUserByID(ctx, u.ID); err != nil {
		op.Error(err)
	} else {
		op.SetWebAttrs(attribute.Bool("user_is_admin_after", stored.IsAdmin), attribute.Bool("user_is_active_after", stored.IsActive),
			attribute.Bool("user_is_restricted_after", stored.IsRestricted), attribute.Bool("user_prohibit_login_after", stored.ProhibitLogin))
	}
	if enrolled, err := auth.HasTwoFactorOrWebAuthn(ctx, u.ID); err != nil {
		op.Error(err)
	} else {
		op.SetWebAttrs(attribute.Bool("user_has_two_factor_after", enrolled))
	}
	op.Outcome("updated")

	ctx.Flash.Success(ctx.Tr("admin.users.update_profile_success"))
	ctx.Redirect(userLink)
}

func ImpersonateUser(ctx *context.Context) {
	op := webop.StartWebOp(ctx, "web_admin_user_impersonate",
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin),
		attribute.Int64("user_id", ctx.PathParamInt64("userid")),
	)
	defer op.End()
	u, err := user_model.GetUserByID(ctx, ctx.PathParamInt64("userid"))
	if err != nil {
		if user_model.IsErrUserNotExist(err) {
			op.Outcome("refused_not_found")
		} else {
			op.Fail(err)
		}
		ctx.JSONError("unable to get user")
		return
	}
	op.SetWebAttrs(attribute.Int64("user_type", int64(u.Type)))

	if u.IsTypeBot() {
		op.Outcome("refused_bot")
		ctx.JSONError(ctx.Tr("admin.users.impersonate_bot_not_allowed"))
		return
	}

	err = auth_service.ImpersonateUserContext(ctx, ctx.Session, u)
	if err != nil {
		op.Fail(err)
		ctx.ServerError("unable to impersonate user", err)
		return
	}
	op.Outcome("started")
	audit.Record(ctx, audit_model.UserImpersonation, u)
	ctx.JSONRedirect(setting.AppSubURL + "/user/settings")
}

// DeleteUser response for deleting a user
func DeleteUser(ctx *context.Context) {
	op := webop.StartWebOp(ctx, "web_admin_user_delete",
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin),
		attribute.Int64("user_id", ctx.PathParamInt64("userid")),
		attribute.Bool("purge_requested", ctx.FormBool("purge")),
	)
	defer op.End()
	u, err := user_model.GetUserByID(ctx, ctx.PathParamInt64("userid"))
	if err != nil {
		if user_model.IsErrUserNotExist(err) {
			op.Outcome("refused_not_found")
		} else {
			op.Fail(err)
		}
		ctx.ServerError("GetUserByID", err)
		return
	}

	op.SetWebAttrs(attribute.Bool("user_is_admin_before", u.IsAdmin), attribute.Int64("owner_num_repos_before", int64(u.NumRepos)))
	if orgs, err := org_model.GetUserOrganizations(ctx, u.ID); err != nil {
		op.Error(err)
	} else {
		op.SetWebAttrs(attribute.Int64("user_orgs_before", int64(len(orgs))))
	}

	// admin should not delete themself
	if u.ID == ctx.Doer.ID {
		op.Outcome("refused_self")
		ctx.Flash.Error(ctx.Tr("admin.users.cannot_delete_self"))
		ctx.Redirect(setting.AppSubURL + "/-/admin/users/" + url.PathEscape(ctx.PathParam("userid")))
		return
	}

	if err = user_service.DeleteUser(ctx, u, ctx.FormBool("purge")); err != nil {
		adminUserWriteRefusal(op, err)
		switch {
		case repo_model.IsErrUserOwnRepos(err):
			ctx.Flash.Error(ctx.Tr("admin.users.still_own_repo"))
			ctx.Redirect(setting.AppSubURL + "/-/admin/users/" + url.PathEscape(ctx.PathParam("userid")))
		case org_model.IsErrUserHasOrgs(err):
			ctx.Flash.Error(ctx.Tr("admin.users.still_has_org"))
			ctx.Redirect(setting.AppSubURL + "/-/admin/users/" + url.PathEscape(ctx.PathParam("userid")))
		case packages_model.IsErrUserOwnPackages(err):
			ctx.Flash.Error(ctx.Tr("admin.users.still_own_packages"))
			ctx.Redirect(setting.AppSubURL + "/-/admin/users/" + url.PathEscape(ctx.PathParam("userid")))
		case user_model.IsErrDeleteLastAdminUser(err):
			ctx.Flash.Error(ctx.Tr("auth.last_admin"))
			ctx.Redirect(setting.AppSubURL + "/-/admin/users/" + url.PathEscape(ctx.PathParam("userid")))
		default:
			ctx.ServerError("DeleteUser", err)
		}
		return
	}
	if _, err := user_model.GetUserByID(ctx, u.ID); err == nil {
		op.SetWebAttrs(attribute.Bool("user_exists_after", true))
	} else if user_model.IsErrUserNotExist(err) {
		op.SetWebAttrs(attribute.Bool("user_exists_after", false))
	} else {
		op.Error(err)
	}
	op.Outcome("deleted")
	log.Trace("Account deleted by admin (%s): %s", ctx.Doer.Name, u.Name)

	ctx.Flash.Success(ctx.Tr("admin.users.deletion_success"))
	ctx.Redirect(setting.AppSubURL + "/-/admin/users")
}

func startUserOrgRemoveOp(ctx *context.Context, scope string) *webop.Op {
	return webop.StartWebOp(ctx, "web_admin_user_org_remove",
		attribute.String("org_remove_scope", scope),
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin),
		attribute.Int64("user_id", ctx.PathParamInt64("userid")),
	)
}

// logUserOrgsLeft counts the user's organizations apart from the removal loop, and whether one named org still has them.
func logUserOrgsLeft(ctx *context.Context, op *webop.Op, uid, orgID int64) {
	if orgs, err := org_model.GetUserOrganizations(ctx, uid); err != nil {
		op.Error(err)
	} else {
		op.SetWebAttrs(attribute.Int64("user_orgs_after", int64(len(orgs))))
	}
	if orgID == 0 {
		return
	}
	if isMember, err := org_model.IsOrganizationMember(ctx, orgID, uid); err != nil {
		op.Error(err)
	} else {
		op.SetWebAttrs(attribute.Bool("org_member_after", isMember))
	}
}

func RemoveUserFromOrg(ctx *context.Context) {
	op := startUserOrgRemoveOp(ctx, "one")
	defer op.End()
	u := prepareUserInfo(ctx)
	if ctx.Written() {
		op.Outcome("refused_not_found") // a lookup error answers 500, which fails the span instead
		return
	}

	orgID := ctx.PathParamInt64("org_id")
	op.SetWebAttrs(attribute.Int64("org_id", orgID))
	if orgs, err := org_model.GetUserOrganizations(ctx, u.ID); err != nil {
		op.Error(err)
	} else {
		op.SetWebAttrs(attribute.Int64("user_orgs_before", int64(len(orgs))))
	}
	org, err := org_model.GetOrgByID(ctx, orgID)
	if err != nil {
		op.Fail(err) // an unknown org answers 500 too
		ctx.ServerError("GetOrgByID", err)
		return
	}

	err = org_service.RemoveOrgUser(ctx, org, u)
	logUserOrgsLeft(ctx, op, u.ID, org.ID)
	if org_model.IsErrLastOrgOwner(err) {
		op.SetWebAttrs(attribute.Int64("orgs_refused_last_owner", 1))
		op.Outcome("refused_last_owner")
		ctx.Flash.Error(ctx.Tr("form.last_org_owner"))
		ctx.JSONRedirect("")
		return
	} else if err != nil {
		op.Fail(err)
		ctx.ServerError("RemoveOrgUser", err)
		return
	}
	op.SetWebAttrs(attribute.Int64("orgs_removed", 1), attribute.Int64("orgs_refused_last_owner", 0), attribute.Int64("orgs_failed", 0))
	op.Outcome("done")

	ctx.Flash.Success(ctx.Tr("admin.users.org_removed", org.Name))
	ctx.JSONRedirect("")
}

func RemoveUserFromAllOrgs(ctx *context.Context) {
	op := startUserOrgRemoveOp(ctx, "all")
	defer op.End()
	u := prepareUserInfo(ctx)
	if ctx.Written() {
		op.Outcome("refused_not_found") // a lookup error answers 500, which fails the span instead
		return
	}

	orgs, err := org_model.GetUserOrganizations(ctx, u.ID)
	if err != nil {
		op.Fail(err)
		ctx.ServerError("GetUserOrganizations", err)
		return
	}
	op.SetWebAttrs(attribute.Int64("user_orgs_before", int64(len(orgs))))

	removedCount, lastOwnerCount, failedCount := 0, 0, 0
	for i := range orgs {
		err = org_service.RemoveOrgUser(ctx, orgs[i], u)
		if org_model.IsErrLastOrgOwner(err) {
			lastOwnerCount++
			continue
		} else if err != nil {
			failedCount++
			op.Error(err)
			log.Error("Failed to remove user %s from org %s: %v", u.Name, orgs[i].Name, err)
			continue
		}
		removedCount++
	}
	op.SetWebAttrs(attribute.Int64("orgs_removed", int64(removedCount)), attribute.Int64("orgs_refused_last_owner", int64(lastOwnerCount)), attribute.Int64("orgs_failed", int64(failedCount)))
	logUserOrgsLeft(ctx, op, u.ID, 0)
	op.Outcome(util.Iif(removedCount < len(orgs), "partial", "done"))

	if removedCount < len(orgs) {
		ctx.Flash.Warning(ctx.Tr("admin.users.some_orgs_removed", removedCount, len(orgs)))
	} else {
		ctx.Flash.Success(ctx.Tr("admin.users.all_orgs_removed"))
	}
	ctx.JSONRedirect("")
}

// AvatarPost response for change user's avatar request
func AvatarPost(ctx *context.Context) {
	form := web.GetForm[*forms.AvatarForm](ctx)
	op := webop.StartAvatarOp(ctx, "admin", "update", ctx.PathParamInt64("userid"))
	defer op.End()
	u := prepareUserInfo(ctx)
	if ctx.Written() {
		op.Outcome("refused_not_found") // a lookup error answers 500, which fails the span instead
		return
	}

	err := user_setting.UpdateAvatarSetting(ctx, form, u)
	webop.EndAvatarOp(ctx, op, u.ID, err, true)
	if err != nil {
		ctx.Flash.Error(err.Error())
	} else {
		ctx.Flash.Success(ctx.Tr("settings.update_user_avatar_success"))
	}

	ctx.Redirect(setting.AppSubURL + "/-/admin/users/" + strconv.FormatInt(u.ID, 10))
}

// DeleteAvatar render delete avatar page
func DeleteAvatar(ctx *context.Context) {
	op := webop.StartAvatarOp(ctx, "admin", "delete", ctx.PathParamInt64("userid"))
	defer op.End()
	u := prepareUserInfo(ctx)
	if ctx.Written() {
		op.Outcome("refused_not_found") // a lookup error answers 500, which fails the span instead
		return
	}

	err := user_service.DeleteAvatar(ctx, u)
	webop.EndAvatarOp(ctx, op, u.ID, err, false)
	if err != nil {
		ctx.Flash.Error(err.Error())
	}

	ctx.JSONRedirect(setting.AppSubURL + "/-/admin/users/" + strconv.FormatInt(u.ID, 10))
}

// adminUserWriteRefusal names the refusal a user write's error stands for; anything else is a failure.
func adminUserWriteRefusal(op *webop.Op, err error) {
	switch {
	case user_model.IsErrUserIsNotLocal(err):
		op.Outcome("refused_not_local")
	case user_model.IsErrUserAlreadyExist(err):
		op.Outcome("refused_name_taken")
	case db.IsErrNameReserved(err), db.IsErrNamePatternNotAllowed(err), db.IsErrNameCharsNotAllowed(err):
		op.Outcome("refused_name_invalid")
	case user_model.IsErrEmailAlreadyUsed(err):
		op.Outcome("refused_email_taken")
	case errors.As(err, new(user_model.ErrEmailInvalid)):
		op.Outcome("refused_email_invalid")
	case errors.Is(err, password.ErrMinLength):
		op.Outcome("refused_password_too_short")
	case errors.Is(err, password.ErrComplexity):
		op.Outcome("refused_password_complexity")
	case errors.Is(err, password.ErrIsPwned):
		op.Outcome("refused_password_pwned")
	case user_model.IsErrDeleteLastAdminUser(err):
		op.Outcome("refused_last_admin")
	case errors.Is(err, user_model.ErrBotCanNotBeAdmin):
		op.Outcome("refused_bot_admin")
	case repo_model.IsErrUserOwnRepos(err):
		op.Outcome("refused_owns_repos")
	case org_model.IsErrUserHasOrgs(err):
		op.Outcome("refused_has_orgs")
	case packages_model.IsErrUserOwnPackages(err):
		op.Outcome("refused_owns_packages")
	case errors.Is(err, util.ErrInvalidArgument):
		op.Outcome("refused_invalid_argument")
	default:
		op.Fail(err)
	}
}
