// Copyright 2015 The Gogs Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package user

import (
	"net/http"

	"gitea.dev/models/db"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/setting"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/web"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/context"
	"gitea.dev/services/convert"
	user_service "gitea.dev/services/user"

	"go.opentelemetry.io/otel/attribute"
)

// ListEmails list all of the authenticated user's email addresses
// see https://github.com/gogits/go-gogs-client/wiki/Users-Emails#list-email-addresses-for-a-user
func ListEmails(ctx *context.APIContext) {
	// swagger:operation GET /user/emails user userListEmails
	// ---
	// summary: List the authenticated user's email addresses
	// produces:
	// - application/json
	// responses:
	//   "200":
	//     "$ref": "#/responses/EmailList"
	span := utils.StartAPISpan(ctx, "api_user_list", attribute.String("api_operation", "user.ListEmails"))
	defer span.End()

	emails, err := user_model.GetEmailAddresses(ctx, ctx.Doer.ID)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	apiEmails := make([]*api.Email, len(emails))
	otherOwner := 0
	for i := range emails {
		if emails[i].UID != ctx.Doer.ID {
			otherOwner++
		}
		apiEmails[i] = convert.ToEmail(emails[i])
	}
	span.LogAPIAttrs(listAttrs(ctx, ctx.Doer.ID, 0, len(apiEmails), int64(len(emails)), otherOwner, 0)...)
	ctx.JSON(http.StatusOK, &apiEmails)
}

// AddEmail add an email address
func AddEmail(ctx *context.APIContext) {
	// swagger:operation POST /user/emails user userAddEmail
	// ---
	// summary: Add email addresses
	// produces:
	// - application/json
	// parameters:
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/CreateEmailOption"
	// responses:
	//   '201':
	//     "$ref": "#/responses/EmailList"
	//   "400":
	//     "$ref": "#/responses/error"
	//   "409":
	//     "$ref": "#/responses/error"
	//   "422":
	//     "$ref": "#/responses/validationError"
	span := utils.StartAPISpan(ctx, "api_user_add_email")
	defer span.End()

	disabled := user_model.IsFeatureDisabledWithLoginType(ctx.Doer, setting.UserFeatureManageCredentials)
	span.LogAPIAttrs(attribute.Bool("credentials_management_disabled", disabled))
	if disabled {
		span.Outcome("refused_feature_disabled")
		ctx.APIErrorNotFound("emails are not allowed to be changed")
		return
	}

	form := web.GetForm[*api.CreateEmailOption](ctx)
	span.LogAPIAttrs(attribute.Int("emails_requested", len(form.Emails)))
	logEmailCount(ctx, span, false)
	if len(form.Emails) == 0 {
		ctx.APIError(http.StatusUnprocessableEntity, "Email list empty")
		return
	}

	if err := user_service.AddEmailAddresses(ctx, ctx.Doer, form.Emails); err != nil {
		ctx.APIErrorAuto(err)
		return
	}
	logEmailCount(ctx, span, true)

	emails, err := user_model.GetEmailAddresses(ctx, ctx.Doer.ID)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	apiEmails := make([]*api.Email, 0, len(emails))
	for _, email := range emails {
		apiEmails = append(apiEmails, convert.ToEmail(email))
	}
	ctx.JSON(http.StatusCreated, apiEmails)
}

// DeleteEmail delete email
func DeleteEmail(ctx *context.APIContext) {
	// swagger:operation DELETE /user/emails user userDeleteEmail
	// ---
	// summary: Delete email addresses
	// produces:
	// - application/json
	// parameters:
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/DeleteEmailOption"
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_user_delete_email")
	defer span.End()

	disabled := user_model.IsFeatureDisabledWithLoginType(ctx.Doer, setting.UserFeatureManageCredentials)
	span.LogAPIAttrs(attribute.Bool("credentials_management_disabled", disabled))
	if disabled {
		span.Outcome("refused_feature_disabled")
		ctx.APIErrorNotFound("emails are not allowed to be changed")
		return
	}

	form := web.GetForm[*api.DeleteEmailOption](ctx)
	span.LogAPIAttrs(attribute.Int("emails_requested", len(form.Emails)))
	logEmailCount(ctx, span, false)
	if len(form.Emails) == 0 {
		logEmailCount(ctx, span, true)
		ctx.Status(http.StatusNoContent)
		return
	}

	if err := user_service.DeleteEmailAddresses(ctx, ctx.Doer, form.Emails); err != nil {
		if user_model.IsErrEmailAddressNotExist(err) {
			ctx.APIError(http.StatusNotFound, err.Error())
		} else {
			ctx.APIErrorInternal(err) // a primary address asked for deletion is answered 500 as well
		}
		return
	}
	logEmailCount(ctx, span, true)
	ctx.Status(http.StatusNoContent)
}

// logEmailCount counts the user's addresses apart from the service's own count.
func logEmailCount(ctx *context.APIContext, span *utils.APISpan, after bool) {
	n, err := db.GetEngine(ctx).Where("uid = ?", ctx.Doer.ID).Count(new(user_model.EmailAddress))
	if err != nil {
		span.Fail(err)
		return
	}
	if after {
		span.LogAPIAttrs(attribute.Int64("emails_after", n))
	} else {
		span.LogAPIAttrs(attribute.Int64("emails_before", n))
	}
}
