// Copyright 2014 The Gogs Authors. All rights reserved.
// Copyright 2018 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package setting

import (
	"errors"
	"net/http"
	"time"

	org_model "gitea.dev/models/organization"
	packages_model "gitea.dev/models/packages"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/auth/password"
	"gitea.dev/modules/log"
	"gitea.dev/modules/optional"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/templates"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"
	"gitea.dev/modules/web"
	"gitea.dev/routers/web/webop"
	"gitea.dev/services/auth"
	"gitea.dev/services/auth/source/db"
	"gitea.dev/services/auth/source/smtp"
	"gitea.dev/services/context"
	"gitea.dev/services/forms"
	"gitea.dev/services/mailer"
	"gitea.dev/services/user"

	"go.opentelemetry.io/otel/attribute"
)

const (
	tplSettingsAccount templates.TplName = "user/settings/account"
)

// Account renders change user's password, user's email and user suicide page
func Account(ctx *context.Context) {
	op := startSettingsPage(ctx, "account")
	defer op.End()
	if user_model.IsFeatureDisabledWithLoginType(ctx.Doer, setting.UserFeatureManageCredentials, setting.UserFeatureDeletion) {
		op.Outcome("refused_feature_disabled")
		ctx.NotFound(errors.New("account setting are not allowed to be changed"))
		return
	}
	op.Outcome("shown")

	ctx.Data["Title"] = ctx.Tr("settings.account")
	ctx.Data["PageIsSettingsAccount"] = true
	ctx.Data["Email"] = ctx.Doer.Email

	loadAccountData(ctx)

	ctx.HTML(http.StatusOK, tplSettingsAccount)
}

// AccountPost response for change user's password
func AccountPost(ctx *context.Context) {
	form := web.GetForm[*forms.ChangePasswordForm](ctx)
	op := webop.StartWebOp(ctx, "web_settings_password_change",
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.Bool("credentials_management_disabled", user_model.IsFeatureDisabledWithLoginType(ctx.Doer, setting.UserFeatureManageCredentials)),
		attribute.Bool("old_password_required", ctx.Doer.IsPasswordSet()),
		attribute.Int64("password_length", int64(len(form.Password))),
		attribute.Int64("min_password_length", int64(setting.MinPasswordLength)),
		attribute.Bool("password_retype_matches", form.Password == form.Retype),
	)
	defer op.End()
	if user_model.IsFeatureDisabledWithLoginType(ctx.Doer, setting.UserFeatureManageCredentials) {
		op.Outcome("refused_feature_disabled")
		ctx.NotFound(errors.New("password setting is not allowed to be changed"))
		return
	}

	ctx.Data["Title"] = ctx.Tr("settings_title")
	ctx.Data["PageIsSettingsAccount"] = true
	ctx.Data["Email"] = ctx.Doer.Email

	if ctx.HasError() {
		op.Outcome("refused_form_invalid")
		loadAccountData(ctx)

		ctx.HTML(http.StatusOK, tplSettingsAccount)
		return
	}

	if ctx.Doer.IsPasswordSet() && !ctx.Doer.ValidatePassword(form.OldPassword) {
		op.Outcome("refused_wrong_old_password")
		ctx.Flash.Error(ctx.Tr("settings.password_incorrect"))
	} else if form.Password != form.Retype {
		op.Outcome("refused_password_mismatch")
		ctx.Flash.Error(ctx.Tr("form.password_not_match"))
	} else {
		opts := &user.UpdateAuthOptions{
			Password:           optional.Some(form.Password),
			MustChangePassword: optional.Some(false),
		}
		if err := user.UpdateAuth(ctx, ctx.Doer, opts); err != nil {
			switch {
			case errors.Is(err, password.ErrMinLength):
				op.Outcome("refused_password_too_short")
				ctx.Flash.Error(ctx.Tr("auth.password_too_short", setting.MinPasswordLength))
			case errors.Is(err, password.ErrComplexity):
				op.Outcome("refused_password_complexity")
				ctx.Flash.Error(password.BuildComplexityError(ctx.Locale))
			case errors.Is(err, password.ErrIsPwned):
				op.Outcome("refused_password_pwned")
				ctx.Flash.Error(ctx.Tr("auth.password_pwned", "https://haveibeenpwned.com/Passwords"))
			case password.IsErrIsPwnedRequest(err):
				op.Fail(err)
				ctx.Flash.Error(ctx.Tr("auth.password_pwned_err"))
			default:
				op.Fail(err)
				ctx.ServerError("UpdateAuth", err)
				return
			}
		} else {
			op.Outcome("changed")
			ctx.Flash.Success(ctx.Tr("settings.change_password_success"))
		}
	}

	ctx.Redirect(setting.AppSubURL + "/user/settings/account")
}

// EmailPost response for change user's email
func EmailPost(ctx *context.Context) {
	op := webop.StartWebOp(ctx, "web_settings_email_change",
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.String("email_action", util.IfZero(ctx.FormString("_method"), "ADD")),
		attribute.Bool("credentials_management_disabled", user_model.IsFeatureDisabledWithLoginType(ctx.Doer, setting.UserFeatureManageCredentials)),
		attribute.Bool("register_email_confirm", setting.Service.RegisterEmailConfirm),
	)
	defer op.End()
	if user_model.IsFeatureDisabledWithLoginType(ctx.Doer, setting.UserFeatureManageCredentials) {
		op.Outcome("refused_feature_disabled")
		ctx.NotFound(errors.New("emails are not allowed to be changed"))
		return
	}

	form := web.GetForm[*forms.AddEmailForm](ctx)
	ctx.Data["Title"] = ctx.Tr("settings_title")
	ctx.Data["PageIsSettingsAccount"] = true
	ctx.Data["Email"] = ctx.Doer.Email

	// Make email address primary.
	if ctx.FormString("_method") == "PRIMARY" {
		op.SetWebAttrs(attribute.Int64("email_id", ctx.FormInt64("id")))
		if err := user_model.MakeActiveEmailPrimary(ctx, ctx.Doer.ID, ctx.FormInt64("id")); err != nil {
			if user_model.IsErrEmailAddressNotExist(err) {
				op.Outcome("refused_not_found")
				ctx.Flash.Error(ctx.Tr("settings.email_primary_not_found"))
				ctx.Redirect(setting.AppSubURL + "/user/settings/account")
				return
			}
			op.Fail(err)
			ctx.ServerError("MakeEmailPrimary", err)
			return
		}
		if email, err := user_model.GetEmailAddressByID(ctx, ctx.Doer.ID, ctx.FormInt64("id")); err != nil {
			op.Error(err)
		} else if email != nil {
			op.SetWebAttrs(attribute.Bool("email_is_primary_after", email.IsPrimary), attribute.Bool("email_is_activated", email.IsActivated))
		}
		op.Outcome("made_primary")

		log.Trace("Email made primary: %s", ctx.Doer.Name)
		ctx.Redirect(setting.AppSubURL + "/user/settings/account")
		return
	}
	// Send activation Email
	if ctx.FormString("_method") == "SENDACTIVATION" {
		var address string
		if ctx.Cache.IsExist("MailResendLimit_" + ctx.Doer.LowerName) {
			op.Outcome("refused_resend_limit")
			log.Error("Send activation: activation still pending")
			ctx.Redirect(setting.AppSubURL + "/user/settings/account")
			return
		}

		id := ctx.FormInt64("id")
		op.SetWebAttrs(attribute.Int64("email_id", id))
		email, err := user_model.GetEmailAddressByID(ctx, ctx.Doer.ID, id)
		if err != nil {
			op.Fail(err)
			log.Error("GetEmailAddressByID(%d,%d) error: %v", ctx.Doer.ID, id, err)
			ctx.Redirect(setting.AppSubURL + "/user/settings/account")
			return
		}
		if email == nil {
			op.Outcome("refused_not_found")
			log.Warn("Send activation failed: EmailAddress[%d] not found for user: %-v", id, ctx.Doer)
			ctx.Redirect(setting.AppSubURL + "/user/settings/account")
			return
		}
		op.SetWebAttrs(attribute.Bool("email_is_activated", email.IsActivated), attribute.Bool("email_is_primary", email.IsPrimary), attribute.Bool("actor_is_active", ctx.Doer.IsActive))
		if email.IsActivated {
			op.Outcome("skipped_already_activated")
			log.Debug("Send activation failed: email %s is already activated for user: %-v", email.Email, ctx.Doer)
			ctx.Redirect(setting.AppSubURL + "/user/settings/account")
			return
		}
		if email.IsPrimary {
			if ctx.Doer.IsActive && !setting.Service.RegisterEmailConfirm {
				op.Outcome("skipped_already_activated")
				log.Debug("Send activation failed: email %s is already activated for user: %-v", email.Email, ctx.Doer)
				ctx.Redirect(setting.AppSubURL + "/user/settings/account")
				return
			}
			// Only fired when the primary email is inactive (Wrong state)
			mailer.SendActivateAccountMail(ctx.Locale, ctx.Doer)
		} else {
			mailer.SendActivateEmailMail(ctx.Doer, email.Email)
		}
		address = email.Email
		op.Outcome("activation_mail_queued")

		if err := ctx.Cache.Put("MailResendLimit_"+ctx.Doer.LowerName, ctx.Doer.LowerName, 180); err != nil {
			op.Error(err)
			log.Error("Set cache(MailResendLimit) fail: %v", err)
		}

		ctx.Flash.Info(ctx.Tr("settings.add_email_confirmation_sent", address, timeutil.MinutesToFriendly(setting.Service.ActiveCodeLives, ctx.Locale)))
		ctx.Redirect(setting.AppSubURL + "/user/settings/account")
		return
	}

	if ctx.HasError() {
		op.Outcome("refused_form_invalid")
		loadAccountData(ctx)

		ctx.HTML(http.StatusOK, tplSettingsAccount)
		return
	}

	if err := user.AddEmailAddresses(ctx, ctx.Doer, []string{form.Email}); err != nil {
		if user_model.IsErrEmailAlreadyUsed(err) {
			op.Outcome("refused_email_taken")
			loadAccountData(ctx)

			ctx.RenderWithErrDeprecated(ctx.Tr("form.email_been_used"), tplSettingsAccount, &form)
		} else if errors.Is(err, util.ErrInvalidArgument) {
			op.Outcome("refused_email_invalid")
			loadAccountData(ctx)

			ctx.RenderWithErrDeprecated(ctx.Tr("form.email_invalid"), tplSettingsAccount, &form)
		} else {
			op.Fail(err)
			ctx.ServerError("AddEmailAddresses", err)
		}
		return
	}
	op.Outcome("added")

	// Send confirmation email
	if setting.Service.RegisterEmailConfirm {
		op.Outcome("added_activation_mail_queued")
		mailer.SendActivateEmailMail(ctx.Doer, form.Email)
		if err := ctx.Cache.Put("MailResendLimit_"+ctx.Doer.LowerName, ctx.Doer.LowerName, 180); err != nil {
			op.Error(err)
			log.Error("Set cache(MailResendLimit) fail: %v", err)
		}

		ctx.Flash.Info(ctx.Tr("settings.add_email_confirmation_sent", form.Email, timeutil.MinutesToFriendly(setting.Service.ActiveCodeLives, ctx.Locale)))
	} else {
		ctx.Flash.Success(ctx.Tr("settings.add_email_success"))
	}

	log.Trace("Email address added: %s", form.Email)
	ctx.Redirect(setting.AppSubURL + "/user/settings/account")
}

// DeleteEmail response for delete user's email
func DeleteEmail(ctx *context.Context) {
	op := webop.StartWebOp(ctx, "web_settings_email_delete",
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.Int64("email_id", ctx.FormInt64("id")),
		attribute.Bool("credentials_management_disabled", user_model.IsFeatureDisabledWithLoginType(ctx.Doer, setting.UserFeatureManageCredentials)),
	)
	defer op.End()
	if user_model.IsFeatureDisabledWithLoginType(ctx.Doer, setting.UserFeatureManageCredentials) {
		op.Outcome("refused_feature_disabled")
		ctx.NotFound(errors.New("emails are not allowed to be changed"))
		return
	}
	if emails, err := user_model.GetEmailAddresses(ctx, ctx.Doer.ID); err != nil {
		op.Error(err)
	} else {
		op.SetWebAttrs(attribute.Int64("user_emails_before", int64(len(emails))))
	}
	email, err := user_model.GetEmailAddressByID(ctx, ctx.Doer.ID, ctx.FormInt64("id"))
	if err != nil || email == nil {
		if err == nil {
			op.Outcome("refused_not_found") // an unknown id, though ServerError(nil) answers it 500
		}
		ctx.ServerError("GetEmailAddressByID", err)
		return
	}
	op.SetWebAttrs(attribute.Bool("email_is_primary", email.IsPrimary), attribute.Int64("email_user_id", email.UID))

	if err := user.DeleteEmailAddresses(ctx, ctx.Doer, []string{email.Email}); err != nil {
		if user_model.IsErrPrimaryEmailCannotDelete(err) {
			op.Outcome("refused_primary")
		} else {
			op.Fail(err)
		}
		ctx.ServerError("DeleteEmailAddresses", err)
		return
	}
	if emails, err := user_model.GetEmailAddresses(ctx, ctx.Doer.ID); err != nil {
		op.Error(err)
	} else {
		op.SetWebAttrs(attribute.Int64("user_emails_after", int64(len(emails))))
	}
	op.Outcome("deleted")
	log.Trace("Email address deleted: %s", ctx.Doer.Name)

	ctx.Flash.Success(ctx.Tr("settings.email_deletion_success"))
	ctx.JSONRedirect(setting.AppSubURL + "/user/settings/account")
}

// DeleteAccount render user suicide page and response for delete user himself
func DeleteAccount(ctx *context.Context) {
	op := webop.StartWebOp(ctx, "web_settings_account_delete",
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin),
		attribute.Bool("account_deletion_disabled", user_model.IsFeatureDisabledWithLoginType(ctx.Doer, setting.UserFeatureDeletion)),
		attribute.Int64("password_length", int64(len(ctx.FormString("password")))),
	)
	defer op.End()
	if user_model.IsFeatureDisabledWithLoginType(ctx.Doer, setting.UserFeatureDeletion) {
		op.Outcome("refused_feature_disabled")
		ctx.HTTPError(http.StatusNotFound)
		return
	}

	if _, _, err := auth.UserSignIn(ctx, ctx.Doer.Name, ctx.FormString("password")); err != nil {
		op.Outcome("refused_password_check")
		switch {
		case user_model.IsErrUserNotExist(err):
			ctx.JSONError(ctx.Tr("form.user_not_exist"))
		case errors.Is(err, smtp.ErrUnsupportedLoginType):
			ctx.JSONError(ctx.Tr("form.unsupported_login_type"))
		case errors.As(err, &db.ErrUserPasswordNotSet{}):
			ctx.JSONError(ctx.Tr("form.unset_password"))
		case errors.As(err, &db.ErrUserPasswordInvalid{}):
			ctx.JSONError(ctx.Tr("form.enterred_invalid_password"))
		default:
			op.Fail(err)
			ctx.ServerError("UserSignIn", err)
		}
		return
	}

	// admin should not delete themself
	if ctx.Doer.IsAdmin {
		op.Outcome("refused_admin_self")
		ctx.JSONError(ctx.Tr("form.admin_cannot_delete_self"))
		return
	}

	if err := user.DeleteUser(ctx, ctx.Doer, false); err != nil {
		switch {
		case repo_model.IsErrUserOwnRepos(err):
			op.Outcome("refused_owns_repos")
			ctx.JSONError(ctx.Tr("form.still_own_repo"))
		case org_model.IsErrUserHasOrgs(err):
			op.Outcome("refused_has_orgs")
			ctx.JSONError(ctx.Tr("form.still_has_org"))
		case packages_model.IsErrUserOwnPackages(err):
			op.Outcome("refused_owns_packages")
			ctx.JSONError(ctx.Tr("form.still_own_packages"))
		case user_model.IsErrDeleteLastAdminUser(err):
			op.Outcome("refused_last_admin")
			ctx.JSONError(ctx.Tr("auth.last_admin"))
		default:
			op.Fail(err)
			ctx.ServerError("DeleteUser", err)
		}
		return
	}
	if _, err := user_model.GetUserByID(ctx, ctx.Doer.ID); err == nil {
		op.SetWebAttrs(attribute.Bool("user_exists_after", true))
	} else if user_model.IsErrUserNotExist(err) {
		op.SetWebAttrs(attribute.Bool("user_exists_after", false))
	} else {
		op.Error(err)
	}
	op.Outcome("deleted")

	ctx.JSONRedirect(setting.AppSubURL + "/")
}

func loadAccountData(ctx *context.Context) {
	emlist, err := user_model.GetEmailAddresses(ctx, ctx.Doer.ID)
	if err != nil {
		ctx.ServerError("GetEmailAddresses", err)
		return
	}
	type UserEmail struct {
		user_model.EmailAddress
		CanBePrimary bool
	}
	pendingActivation := ctx.Cache.IsExist("MailResendLimit_" + ctx.Doer.LowerName)
	emails := make([]*UserEmail, len(emlist))
	for i, em := range emlist {
		var email UserEmail
		email.EmailAddress = *em
		email.CanBePrimary = em.IsActivated
		emails[i] = &email
	}
	ctx.Data["Emails"] = emails
	ctx.Data["ActivationsPending"] = pendingActivation
	ctx.Data["CanAddEmails"] = !pendingActivation || !setting.Service.RegisterEmailConfirm

	if setting.Service.UserDeleteWithCommentsMaxTime != 0 {
		ctx.Data["UserDeleteWithCommentsMaxTime"] = setting.Service.UserDeleteWithCommentsMaxTime.String()
		ctx.Data["UserDeleteWithComments"] = ctx.Doer.CreatedUnix.AsTime().Add(setting.Service.UserDeleteWithCommentsMaxTime).After(time.Now())
	}
}
