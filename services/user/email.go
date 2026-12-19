// Copyright 2024 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package user

import (
	"context"
	"errors"
	"strings"

	audit_model "gitea.dev/models/audit"
	"gitea.dev/models/db"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/util"
	"gitea.dev/services/audit"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// ReplacePrimaryEmailAddress replaces the user's primary email address with the given email address.
// It also updates the user's email field to match the new primary email address.
func ReplacePrimaryEmailAddress(ctx context.Context, u *user_model.User, emailStr string) (err error) {
	ctx, span := tracer.Start(ctx, "user_email_primary_replace", trace.WithAttributes(
		attribute.Int64("user_id", u.ID),
	))
	outcome := "failed"
	defer func() {
		if outcome == "replaced" {
			span.SetAttributes(emailStateAttrs(ctx, u.ID, "after")...)
		}
		endEmailSpan(span, outcome, err)
	}()
	// FIXME: this check is from old logic, but it is not right, there are far more user types, not only "organization"
	if u.IsOrganization() {
		outcome = "refused_org"
		return util.NewInvalidArgumentErrorf("user %s is an organization", u.Name)
	}

	if strings.EqualFold(u.Email, emailStr) {
		outcome = "skipped_same_email"
		return nil
	}

	if err := user_model.ValidateEmail(emailStr); err != nil {
		outcome = "refused_invalid_email"
		return err
	}

	var newEmail *user_model.EmailAddress
	if err := db.WithTx(ctx, func(ctx context.Context) error {
		// Check if address exists already
		email, err := user_model.GetEmailAddressByEmail(ctx, emailStr)
		if err != nil && !errors.Is(err, util.ErrNotExist) {
			return err
		}
		if email != nil {
			if email.IsPrimary && email.UID == u.ID {
				outcome = "skipped_already_primary"
				return nil
			}
			outcome = "refused_email_used"
			return user_model.ErrEmailAlreadyUsed{Email: emailStr}
		}

		// Remove old primary address
		primary, err := user_model.GetPrimaryEmailAddressOfUser(ctx, u.ID)
		if err != nil {
			return err
		}
		if _, err := db.DeleteByID[user_model.EmailAddress](ctx, primary.ID); err != nil {
			return err
		}

		// Insert new primary address
		newEmail = &user_model.EmailAddress{
			UID:         u.ID,
			Email:       emailStr,
			IsActivated: true,
			IsPrimary:   true,
		}
		if _, err := user_model.InsertEmailAddress(ctx, newEmail); err != nil {
			return err
		}

		u.Email = emailStr
		return user_model.UpdateUserCols(ctx, u, "email")
	}); err != nil {
		return err
	}

	if newEmail != nil {
		outcome = "replaced"
		audit.Record(ctx, audit_model.UserEmailPrimaryChange, u, "email", newEmail.Email)
	}

	return nil
}

// emailStateAttrs counts a user's addresses apart from the change: all, primary ones, and whether the user row agrees with the primary.
func emailStateAttrs(ctx context.Context, uid int64, when string) []attribute.KeyValue {
	all, _ := db.GetEngine(ctx).Where("uid = ?", uid).Count(new(user_model.EmailAddress))
	primaries, _ := db.GetEngine(ctx).Where("uid = ? AND is_primary = ?", uid, true).Count(new(user_model.EmailAddress))
	if when == "before" {
		return []attribute.KeyValue{attribute.Int64("emails_before", all)}
	}
	attrs := []attribute.KeyValue{attribute.Int64("emails_after", all), attribute.Int64("email_primary_count", primaries)}
	if u, err := user_model.GetUserByID(ctx, uid); err == nil {
		primary, err := user_model.GetPrimaryEmailAddressOfUser(ctx, uid)
		attrs = append(attrs, attribute.Bool("user_email_is_primary", err == nil && strings.EqualFold(primary.Email, u.Email)))
	}
	return attrs
}

func isEmailClientError(err error) bool {
	return user_model.IsErrEmailAlreadyUsed(err) || user_model.IsErrPrimaryEmailCannotDelete(err) ||
		errors.Is(err, util.ErrInvalidArgument) || errors.Is(err, util.ErrNotExist)
}

func endEmailSpan(span trace.Span, outcome string, err error) {
	span.SetAttributes(attribute.String("outcome", outcome))
	if strings.HasPrefix(outcome, "refused_") || isEmailClientError(err) {
		err = nil
	}
	endSpan(span, err)
}

func AddEmailAddresses(ctx context.Context, u *user_model.User, emailsToAdd []string) (err error) {
	emails := make([]*user_model.EmailAddress, 0, len(emailsToAdd))
	ctx, span := tracer.Start(ctx, "user_email_add", trace.WithAttributes(append(emailStateAttrs(ctx, u.ID, "before"),
		attribute.Int64("user_id", u.ID),
		attribute.Int64("emails_requested", int64(len(emailsToAdd))),
	)...))
	outcome := "failed"
	defer func() {
		if err != nil && outcome == "failed" && (user_model.IsErrEmailAlreadyUsed(err) || errors.Is(err, util.ErrInvalidArgument)) {
			outcome = "refused_invalid_or_used"
		}
		span.SetAttributes(append(emailStateAttrs(ctx, u.ID, "after"), attribute.Int64("emails_changed", int64(util.Iif(err == nil, len(emails), 0))))...)
		endEmailSpan(span, outcome, err)
	}()

	// Audit only after the transaction committed, so a partial batch neither persists nor records.
	if err := db.WithTx(ctx, func(ctx context.Context) error {
		for _, emailStr := range emailsToAdd {
			if err := user_model.ValidateEmail(emailStr); err != nil {
				return err
			}

			// Check if address exists already
			email, err := user_model.GetEmailAddressByEmail(ctx, emailStr)
			if err != nil && !errors.Is(err, util.ErrNotExist) {
				return err
			}
			if email != nil {
				return user_model.ErrEmailAlreadyUsed{Email: emailStr}
			}

			// Insert new address
			email = &user_model.EmailAddress{
				UID:         u.ID,
				Email:       emailStr,
				IsActivated: !setting.Service.RegisterEmailConfirm,
				IsPrimary:   false,
			}
			if _, err := user_model.InsertEmailAddress(ctx, email); err != nil {
				return err
			}

			emails = append(emails, email)
		}

		return nil
	}); err != nil {
		return err
	}

	for _, email := range emails {
		audit.Record(ctx, audit_model.UserEmailAdd, u, "email", email.Email)
	}

	outcome = "added"
	return nil
}

func DeleteEmailAddresses(ctx context.Context, u *user_model.User, emailsToRemove []string) (err error) {
	emails := make([]*user_model.EmailAddress, 0, len(emailsToRemove))
	ctx, span := tracer.Start(ctx, "user_email_delete", trace.WithAttributes(append(emailStateAttrs(ctx, u.ID, "before"),
		attribute.Int64("user_id", u.ID),
		attribute.Int64("emails_requested", int64(len(emailsToRemove))),
	)...))
	outcome := "failed"
	defer func() {
		if err != nil && outcome == "failed" && (user_model.IsErrPrimaryEmailCannotDelete(err) || errors.Is(err, util.ErrNotExist)) {
			outcome = "refused_primary_or_missing"
		}
		span.SetAttributes(append(emailStateAttrs(ctx, u.ID, "after"), attribute.Int64("emails_changed", int64(util.Iif(err == nil, len(emails), 0))))...)
		endEmailSpan(span, outcome, err)
	}()

	// Audit only after the transaction committed, so a partial batch neither persists nor records.
	if err := db.WithTx(ctx, func(ctx context.Context) error {
		for _, emailStr := range emailsToRemove {
			// Check if address exists
			email, err := user_model.GetEmailAddressOfUser(ctx, emailStr, u.ID)
			if err != nil {
				return err
			}
			if email.IsPrimary {
				return user_model.ErrPrimaryEmailCannotDelete{Email: emailStr}
			}

			// Remove address
			if _, err := db.DeleteByID[user_model.EmailAddress](ctx, email.ID); err != nil {
				return err
			}

			emails = append(emails, email)
		}

		return nil
	}); err != nil {
		return err
	}

	for _, email := range emails {
		audit.Record(ctx, audit_model.UserEmailRemove, u, "email", email.Email)
	}

	outcome = "deleted"
	return nil
}
