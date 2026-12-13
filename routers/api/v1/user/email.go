// Copyright 2015 The Gogs Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package user

import (
	"net/http"
	"strings"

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

	emails, err := user_model.GetEmailAddresses(ctx, ctx.Doer.ID)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	apiEmails := make([]*api.Email, len(emails))
	for i := range emails {
		apiEmails[i] = convert.ToEmail(emails[i])
	}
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

	form := web.GetForm[*api.CreateEmailOption](ctx)
	span := utils.StartAction(ctx, "api_email_change",
		attribute.Int64("user_id", ctx.Doer.ID),
		attribute.String("email_action", "add"),
		attribute.Int("emails_requested", len(form.Emails)),
		attribute.Bool("email_management_disabled", user_model.IsFeatureDisabledWithLoginType(ctx.Doer, setting.UserFeatureManageCredentials)))
	defer utils.EndAction(ctx, span)
	if user_model.IsFeatureDisabledWithLoginType(ctx.Doer, setting.UserFeatureManageCredentials) {
		ctx.APIErrorNotFound("emails are not allowed to be changed")
		return
	}

	if len(form.Emails) == 0 {
		ctx.APIError(http.StatusUnprocessableEntity, "Email list empty")
		return
	}

	if err := user_service.AddEmailAddresses(ctx, ctx.Doer, form.Emails); err != nil {
		ctx.APIErrorAuto(err)
		return
	}

	emails, err := user_model.GetEmailAddresses(ctx, ctx.Doer.ID)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	apiEmails := make([]*api.Email, 0, len(emails))
	for _, email := range emails {
		apiEmails = append(apiEmails, convert.ToEmail(email))
	}
	span.SetAttributes(attribute.Int("emails_requested_missing_after", countRequestedEmails(emails, form.Emails, false)),
		attribute.Int("emails_stored_after", len(emails)))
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

	form := web.GetForm[*api.DeleteEmailOption](ctx)
	span := utils.StartAction(ctx, "api_email_change",
		attribute.Int64("user_id", ctx.Doer.ID),
		attribute.String("email_action", "delete"),
		attribute.Int("emails_requested", len(form.Emails)),
		attribute.Bool("email_management_disabled", user_model.IsFeatureDisabledWithLoginType(ctx.Doer, setting.UserFeatureManageCredentials)))
	defer utils.EndAction(ctx, span)
	if user_model.IsFeatureDisabledWithLoginType(ctx.Doer, setting.UserFeatureManageCredentials) {
		ctx.APIErrorNotFound("emails are not allowed to be changed")
		return
	}

	if len(form.Emails) == 0 {
		ctx.Status(http.StatusNoContent)
		return
	}

	if err := user_service.DeleteEmailAddresses(ctx, ctx.Doer, form.Emails); err != nil {
		if user_model.IsErrEmailAddressNotExist(err) {
			ctx.APIError(http.StatusNotFound, err.Error())
		} else {
			ctx.APIErrorInternal(err)
		}
		return
	}
	if after, err := user_model.GetEmailAddresses(ctx, ctx.Doer.ID); err == nil {
		span.SetAttributes(attribute.Int("emails_requested_remaining_after", countRequestedEmails(after, form.Emails, true)),
			attribute.Int("emails_stored_after", len(after)))
	}
	ctx.Status(http.StatusNoContent)
}

// countRequestedEmails counts the requested addresses that are among the stored ones (present) or are not (missing).
func countRequestedEmails(stored []*user_model.EmailAddress, requested []string, present bool) int {
	have := make(map[string]bool, len(stored))
	for _, e := range stored {
		have[strings.ToLower(e.Email)] = true
	}
	n := 0
	for _, r := range requested {
		if have[strings.ToLower(r)] == present {
			n++
		}
	}
	return n
}
