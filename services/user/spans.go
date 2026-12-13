// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package user

import (
	"context"
	"errors"
	"strings"

	"gitea.dev/models/db"
	"gitea.dev/models/organization"
	packages_model "gitea.dev/models/packages"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/logika"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// finishSpan closes span with okOutcome, with specific when the caller names the refusal, with the generic refusal
// the error's kind gives, and otherwise fails it.
func finishSpan(span trace.Span, okOutcome, specific string, err error) {
	outcome := okOutcome
	if err != nil {
		switch {
		case specific != "":
			outcome = specific
		case errors.Is(err, util.ErrNotExist):
			outcome = "refused_not_found"
		case errors.Is(err, util.ErrAlreadyExist):
			outcome = "refused_exists"
		case errors.Is(err, util.ErrPermissionDenied):
			outcome = "refused_permission"
		case errors.Is(err, util.ErrInvalidArgument):
			outcome = "refused_invalid"
		default:
			outcome = "error"
			logika.Fail(span, err)
		}
	}
	span.SetAttributes(attribute.String("outcome", outcome))
	span.End()
}

// RenameUser changes a user's or organization's name, moving what is stored under the old name.
func RenameUser(ctx context.Context, u *user_model.User, newUserName string, doer *user_model.User) (err error) {
	ctx, span := logika.Tracer.Start(ctx, "user_rename", trace.WithAttributes(
		attribute.Int64("subject_user_id", u.ID),
		attribute.Int64("actor_user_id", doer.ID),
		attribute.String("user_name_before", u.Name),
		attribute.String("user_name_requested", newUserName),
		attribute.Bool("user_is_organization", u.IsOrganization()),
	))
	oldName := u.Name
	defer func() {
		specific := ""
		switch {
		case user_model.IsErrUserIsNotLocal(err):
			specific = "refused_not_local"
		case err == nil && newUserName == oldName:
			span.SetAttributes(attribute.String("outcome", "unchanged"))
			span.End()
			return
		}
		if err == nil {
			if stored, getErr := user_model.GetUserByID(ctx, u.ID); getErr == nil {
				span.SetAttributes(attribute.String("user_name_after", stored.Name))
			}
			if !strings.EqualFold(newUserName, oldName) {
				stale, countErr := db.GetEngine(ctx).Where("owner_id = ? AND owner_name = ?", u.ID, oldName).Count(new(repo_model.Repository))
				if countErr == nil {
					span.SetAttributes(attribute.Int64("user_repos_under_old_name_after", stale))
				}
			}
		}
		finishSpan(span, "renamed", specific, err)
	}()
	return renameUser(ctx, u, newUserName, doer)
}

// DeleteUser deletes a user; purge also deletes what the user owns.
func DeleteUser(ctx context.Context, u *user_model.User, purge bool) (err error) {
	ctx, span := logika.Tracer.Start(ctx, "user_delete", trace.WithAttributes(
		attribute.Int64("subject_user_id", u.ID),
		attribute.Bool("user_is_organization", u.IsOrganization()),
		attribute.Bool("user_is_admin", u.IsAdmin),
		attribute.Bool("user_delete_purge", purge),
	))
	defer func() {
		specific := ""
		switch {
		case err != nil && u.IsOrganization():
			specific = "refused_is_organization"
		case user_model.IsErrDeleteLastAdminUser(err):
			specific = "refused_last_admin"
		case repo_model.IsErrUserOwnRepos(err):
			specific = "refused_owns_repos"
		case organization.IsErrUserHasOrgs(err):
			specific = "refused_member_of_orgs"
		case packages_model.IsErrUserOwnPackages(err):
			specific = "refused_owns_packages"
		}
		if err == nil {
			rows, countErr := db.GetEngine(ctx).ID(u.ID).Count(new(user_model.User))
			if countErr == nil {
				span.SetAttributes(attribute.Int64("user_rows_after", rows))
			}
			repos, countErr := repo_model.CountRepositories(ctx, repo_model.CountRepositoryOptions{OwnerID: u.ID})
			if countErr == nil {
				span.SetAttributes(attribute.Int64("user_repos_after", repos))
			}
		}
		finishSpan(span, "deleted", specific, err)
	}()
	return deleteUserAndData(ctx, u, purge)
}

// BlockUser makes blocker block blockee, cutting the ties between them.
func BlockUser(ctx context.Context, doer, blocker, blockee *user_model.User, note string) (err error) {
	ctx, span := logika.Tracer.Start(ctx, "user_block", trace.WithAttributes(
		attribute.Int64("actor_user_id", doer.ID),
		attribute.Int64("blocker_user_id", blocker.ID),
		attribute.Int64("blockee_user_id", blockee.ID),
		attribute.Bool("blocker_is_organization", blocker.IsOrganization()),
		attribute.Bool("blockee_is_organization", blockee.IsOrganization()),
		attribute.Bool("actor_is_admin", doer.IsAdmin),
	))
	defer func() {
		specific := ""
		switch {
		case errors.Is(err, user_model.ErrBlockOrganization):
			specific = "refused_block_organization"
		case errors.Is(err, user_model.ErrCanNotBlock):
			specific = "refused_cannot_block"
		}
		if err == nil {
			span.SetAttributes(attribute.Bool("block_recorded_after", user_model.IsUserBlockedBy(ctx, blockee, blocker.ID)))
			follows, countErr := db.GetEngine(ctx).Where("(user_id = ? AND follow_id = ?) OR (user_id = ? AND follow_id = ?)", blocker.ID, blockee.ID, blockee.ID, blocker.ID).Count(new(user_model.Follow))
			if countErr == nil {
				span.SetAttributes(attribute.Int64("block_follows_after", follows))
			}
		}
		finishSpan(span, "blocked", specific, err)
	}()
	return blockUser(ctx, doer, blocker, blockee, note)
}
