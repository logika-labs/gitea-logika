// Copyright 2020 The Gitea Authors.
// SPDX-License-Identifier: MIT

package admin

import (
	"bytes"
	"net/http"
	"net/url"

	audit_model "gitea.dev/models/audit"
	"gitea.dev/models/db"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/log"
	"gitea.dev/modules/optional"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/templates"
	"gitea.dev/routers/web/webop"
	"gitea.dev/services/audit"
	"gitea.dev/services/context"
	"gitea.dev/services/user"

	"go.opentelemetry.io/otel/attribute"
)

const (
	tplEmails templates.TplName = "admin/emails/list"
)

// Emails show all emails
func Emails(ctx *context.Context) {
	ctx.Data["Title"] = ctx.Tr("admin.emails")
	ctx.Data["PageIsAdminEmails"] = true

	opts := &user_model.SearchEmailOptions{
		ListOptions: db.ListOptions{
			PageSize: setting.UI.Admin.UserPagingNum,
			Page:     ctx.FormInt("page"),
		},
	}

	if opts.Page <= 1 {
		opts.Page = 1
	}

	type ActiveEmail struct {
		user_model.SearchEmailResult
		CanChange bool
	}

	var (
		baseEmails []*user_model.SearchEmailResult
		emails     []ActiveEmail
		count      int64
		err        error
		orderBy    user_model.SearchEmailOrderBy
	)

	ctx.Data["SortType"] = ctx.FormString("sort")
	switch ctx.FormString("sort") {
	case "email":
		orderBy = user_model.SearchEmailOrderByEmail
	case "reverseemail":
		orderBy = user_model.SearchEmailOrderByEmailReverse
	case "username":
		orderBy = user_model.SearchEmailOrderByName
	case "reverseusername":
		orderBy = user_model.SearchEmailOrderByNameReverse
	default:
		ctx.Data["SortType"] = "email"
		orderBy = user_model.SearchEmailOrderByEmail
	}

	opts.Keyword = ctx.FormTrim("q")
	opts.SortType = orderBy
	if len(ctx.FormString("is_activated")) != 0 {
		opts.IsActivated = optional.Some(ctx.FormBool("activated"))
	}
	if len(ctx.FormString("is_primary")) != 0 {
		opts.IsPrimary = optional.Some(ctx.FormBool("primary"))
	}

	if len(opts.Keyword) == 0 || isKeywordValid(opts.Keyword) {
		baseEmails, count, err = user_model.SearchEmails(ctx, opts)
		if err != nil {
			ctx.ServerError("SearchEmails", err)
			return
		}
		emails = make([]ActiveEmail, len(baseEmails))
		for i := range baseEmails {
			emails[i].SearchEmailResult = *baseEmails[i]
			// Don't let the admin deactivate its own primary email address
			// We already know the user is admin
			emails[i].CanChange = ctx.Doer.ID != emails[i].UID || !emails[i].IsPrimary
		}
	}
	ctx.Data["Keyword"] = opts.Keyword
	ctx.Data["Total"] = count
	ctx.Data["Emails"] = emails

	pager := context.NewPagerBuilder(ctx).TotalCount(count).PerPageLimit(opts.PageSize).CurPage(opts.Page).Build()
	ctx.Data["Page"] = pager

	ctx.HTML(http.StatusOK, tplEmails)
}

var nullByte = []byte{0x00}

func isKeywordValid(keyword string) bool {
	return !bytes.Contains([]byte(keyword), nullByte)
}

// ActivateEmail serves a POST request for activating/deactivating a user's email
func ActivateEmail(ctx *context.Context) {
	truefalse := map[string]bool{"1": true, "0": false}

	uid := ctx.FormInt64("uid")
	email := ctx.FormString("email")
	primary, okp := truefalse[ctx.FormString("primary")]
	activate, oka := truefalse[ctx.FormString("activate")]
	op := webop.StartWebOp(ctx, "web_admin_email_activation",
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin),
		attribute.Int64("user_id", uid),
		attribute.String("requested_activate", ctx.FormString("activate")),
	)
	defer op.End()

	if uid == 0 || len(email) == 0 || !okp || !oka {
		op.Outcome("refused_bad_request")
		ctx.HTTPError(http.StatusBadRequest)
		return
	}

	log.Info("Changing activation for User ID: %d, email: %s, primary: %v to %v", uid, email, primary, activate)
	emailMissing := false
	if found, err := user_model.GetEmailAddressOfUser(ctx, email, uid); err == nil {
		op.SetWebAttrs(attribute.Bool("email_is_primary", found.IsPrimary), attribute.Int64("email_user_id", found.UID))
	} else if user_model.IsErrEmailAddressNotExist(err) {
		emailMissing = true
	} else {
		op.Error(err)
	}

	if err := user_model.ActivateUserEmail(ctx, uid, email, activate); err != nil {
		log.Error("ActivateUserEmail(%v,%v,%v): %v", uid, email, activate, err)
		switch {
		case user_model.IsErrEmailAlreadyUsed(err):
			op.Outcome("refused_email_active_elsewhere")
		case user_model.IsErrEmailAddressNotExist(err), user_model.IsErrUserNotExist(err), emailMissing:
			op.Outcome("refused_not_found")
		default:
			op.Fail(err)
		}
		if user_model.IsErrEmailAlreadyUsed(err) {
			ctx.Flash.Error(ctx.Tr("admin.emails.duplicate_active"))
		} else {
			ctx.Flash.Error(ctx.Tr("admin.emails.not_updated", err))
		}
	} else {
		if stored, err := user_model.GetEmailAddressOfUser(ctx, email, uid); err != nil {
			op.Error(err)
		} else {
			op.SetWebAttrs(attribute.Int64("email_id", stored.ID), attribute.Bool("email_is_activated_after", stored.IsActivated))
		}
		op.Outcome("updated")
		// the email already changed, so a failed lookup must not fail the request
		if u, err := user_model.GetUserByID(ctx, uid); err != nil {
			log.Error("GetUserByID(%d) for audit: %v", uid, err)
		} else {
			audit.Record(ctx, audit_model.UserEmailActivate, u, "email", email, "activated", activate)
		}

		log.Info("Activation for User ID: %d, email: %s, primary: %v changed to %v", uid, email, primary, activate)
		ctx.Flash.Info(ctx.Tr("admin.emails.updated"))
	}

	redirect, _ := url.Parse(setting.AppSubURL + "/-/admin/emails")
	q := url.Values{}
	if val := ctx.FormTrim("q"); len(val) > 0 {
		q.Set("q", val)
	}
	if val := ctx.FormTrim("sort"); len(val) > 0 {
		q.Set("sort", val)
	}
	if val := ctx.FormTrim("is_primary"); len(val) > 0 {
		q.Set("is_primary", val)
	}
	if val := ctx.FormTrim("is_activated"); len(val) > 0 {
		q.Set("is_activated", val)
	}
	redirect.RawQuery = q.Encode()
	ctx.Redirect(redirect.String())
}

// DeleteEmail serves a POST request for delete a user's email
func DeleteEmail(ctx *context.Context) {
	op := webop.StartWebOp(ctx, "web_admin_email_delete",
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin),
		attribute.Int64("user_id", ctx.FormInt64("uid")),
		attribute.Int64("email_id", ctx.FormInt64("id")),
	)
	defer op.End()
	u, err := user_model.GetUserByID(ctx, ctx.FormInt64("uid"))
	if err != nil || u == nil {
		if user_model.IsErrUserNotExist(err) {
			op.Outcome("refused_not_found")
		} else {
			op.Fail(err)
		}
		ctx.ServerError("GetUserByID", err)
		return
	}

	email, err := user_model.GetEmailAddressByID(ctx, u.ID, ctx.FormInt64("id"))
	if err != nil || email == nil {
		if err == nil {
			op.Outcome("refused_not_found") // an unknown id, though ServerError(nil) answers it 500
		} else {
			op.Fail(err)
		}
		ctx.ServerError("GetEmailAddressByID", err)
		return
	}
	op.SetWebAttrs(attribute.Bool("email_is_primary", email.IsPrimary), attribute.Int64("email_user_id", email.UID))

	if err := user.DeleteEmailAddresses(ctx, u, []string{email.Email}); err != nil {
		if user_model.IsErrPrimaryEmailCannotDelete(err) {
			op.Outcome("refused_primary")
		} else {
			op.Fail(err)
		}
		if user_model.IsErrPrimaryEmailCannotDelete(err) {
			ctx.Flash.Error(ctx.Tr("admin.emails.delete_primary_email_error"))
			ctx.JSONRedirect("")
			return
		}
		ctx.ServerError("DeleteEmailAddresses", err)
		return
	}
	if left, err := user_model.GetEmailAddressByID(ctx, u.ID, email.ID); err != nil {
		op.Error(err)
	} else {
		op.SetWebAttrs(attribute.Bool("email_exists_after", left != nil))
	}
	op.Outcome("deleted")
	log.Trace("Email address deleted: %s %s", u.Name, email.Email)

	ctx.Flash.Success(ctx.Tr("admin.emails.deletion_success"))
	ctx.JSONRedirect("")
}
