// Copyright 2021 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package user

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	audit_model "gitea.dev/models/audit"
	"gitea.dev/models/db"
	"gitea.dev/models/organization"
	packages_model "gitea.dev/models/packages"
	repo_model "gitea.dev/models/repo"
	system_model "gitea.dev/models/system"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/git/gitrepo"
	"gitea.dev/modules/log"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/storage"
	"gitea.dev/modules/structs"
	"gitea.dev/modules/util"
	"gitea.dev/services/agit"
	asymkey_service "gitea.dev/services/asymkey"
	"gitea.dev/services/audit"
	org_service "gitea.dev/services/org"
	"gitea.dev/services/packages"
	container_service "gitea.dev/services/packages/container"
	repo_service "gitea.dev/services/repository"
	websocket_service "gitea.dev/services/websocket"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// RenameUser renames a user
func RenameUser(ctx context.Context, u *user_model.User, newUserName string, doer *user_model.User) (err error) {
	oldUserName := u.Name
	onlyCapitalization := strings.EqualFold(newUserName, u.Name)
	ctx, span := tracer.Start(ctx, "user_rename", trace.WithAttributes(
		attribute.Int64("user_id", u.ID),
		attribute.Int64("actor_id", doer.ID),
		attribute.Bool("actor_is_admin", doer.IsAdmin),
		attribute.Bool("user_is_org", u.IsOrganization()),
		attribute.Bool("user_is_local", u.IsLocal()),
		attribute.Bool("rename_only_capitalization", onlyCapitalization),
		attribute.Int64("user_name_length", int64(len(newUserName))),
	))
	outcome := "failed"
	defer func() {
		if outcome == "refused_name_taken" {
			if holders, err := countUsersNamed(ctx, newUserName, u.ID); err == nil {
				span.SetAttributes(attribute.Int64("other_users_with_name", holders))
			}
		}
		if outcome == "renamed" {
			stored, err := user_model.GetUserByID(ctx, u.ID)
			if err == nil {
				span.SetAttributes(attribute.Bool("stored_name_matches_requested", stored.Name == newUserName))
			}
			if holders, err := countUsersNamed(ctx, newUserName, u.ID); err == nil {
				span.SetAttributes(attribute.Int64("other_users_with_name", holders))
			}
			if stale, err := db.GetEngine(ctx).Where("owner_id = ? AND owner_name <> ?", u.ID, newUserName).Count(new(repo_model.Repository)); err == nil {
				span.SetAttributes(attribute.Int64("user_repos_with_other_owner_name", stale))
			}
			if !onlyCapitalization {
				if redirectID, err := user_model.LookupUserRedirect(ctx, oldUserName); err == nil {
					span.SetAttributes(attribute.Int64("redirect_old_name_user_id", redirectID))
				}
			}
		}
		span.SetAttributes(attribute.String("outcome", outcome))
		if strings.HasPrefix(outcome, "refused_") {
			endSpan(span, nil)
			return
		}
		endSpan(span, err)
	}()
	if newUserName == u.Name {
		outcome = "skipped_same_name"
		return nil
	}

	// Non-local users are not allowed to change their own username, but admins are
	isExternalUser := !u.IsOrganization() && !u.IsLocal()
	if isExternalUser && !doer.IsAdmin {
		outcome = "refused_not_local"
		return user_model.ErrUserIsNotLocal{UID: u.ID, Name: u.Name}
	}

	if err := user_model.IsUsableUsername(newUserName); err != nil {
		outcome = "refused_unusable_name"
		return err
	}

	if onlyCapitalization {
		u.Name = newUserName
		if err := user_model.UpdateUserCols(ctx, u, "name"); err != nil {
			u.Name = oldUserName
			return err
		}
		if err := repo_model.UpdateRepositoryOwnerNames(ctx, u.ID, newUserName); err != nil {
			return err
		}

		recordNameChange(ctx, u, oldUserName)

		outcome = "renamed"
		return nil
	}

	txCtx, committer, err := db.TxContext(ctx)
	if err != nil {
		return err
	}
	defer committer.Close()

	isExist, err := user_model.IsUserExist(txCtx, u.ID, newUserName)
	if err != nil {
		return err
	}
	if isExist {
		outcome = "refused_name_taken"
		return user_model.ErrUserAlreadyExist{
			Name: newUserName,
		}
	}

	if err = repo_model.UpdateRepositoryOwnerName(txCtx, oldUserName, newUserName); err != nil {
		return err
	}

	if err = user_model.NewUserRedirect(txCtx, u.ID, oldUserName, newUserName); err != nil {
		return err
	}

	if err := agit.UserNameChanged(txCtx, u, newUserName); err != nil {
		return err
	}
	if err := container_service.UpdateRepositoryNames(txCtx, u, newUserName); err != nil {
		return err
	}

	u.Name = newUserName
	u.LowerName = strings.ToLower(newUserName)
	if err := user_model.UpdateUserCols(txCtx, u, "name", "lower_name"); err != nil {
		u.Name = oldUserName
		u.LowerName = strings.ToLower(oldUserName)
		return err
	}

	// Do not fail if directory does not exist
	if err = util.RenameWithRetry(gitrepo.UserLocalPath(oldUserName), gitrepo.UserLocalPath(newUserName)); err != nil && !os.IsNotExist(err) {
		u.Name = oldUserName
		u.LowerName = strings.ToLower(oldUserName)
		return fmt.Errorf("rename user directory: %w", err)
	}

	if err = committer.Commit(); err != nil {
		u.Name = oldUserName
		u.LowerName = strings.ToLower(oldUserName)
		if err2 := util.RenameWithRetry(gitrepo.UserLocalPath(newUserName), gitrepo.UserLocalPath(oldUserName)); err2 != nil && !os.IsNotExist(err2) {
			log.Error("Unable to rollback directory change during failed username change from: %s to: %s. DB Error: %v. Filesystem Error: %v", oldUserName, newUserName, err, err2)
			return fmt.Errorf("failed to rollback directory change during failed username change from: %s to: %s. DB Error: %w. Filesystem Error: %v", oldUserName, newUserName, err, err2)
		}
		return err
	}

	recordNameChange(txCtx, u, oldUserName)

	outcome = "renamed"
	return nil
}

func recordNameChange(ctx context.Context, u *user_model.User, oldUserName string) {
	if u.IsOrganization() {
		audit.Record(ctx, audit_model.OrganizationName, u, "previous_name", oldUserName)
	} else {
		audit.Record(ctx, audit_model.UserName, u, "previous_name", oldUserName)
	}
}

// DeleteUser completely and permanently deletes everything of a user,
// but issues/comments/pulls will be kept and shown as someone has been deleted,
// unless the user is younger than USER_DELETE_WITH_COMMENTS_MAX_DAYS.
func DeleteUser(ctx context.Context, u *user_model.User, purge bool) (err error) {
	attrs := []attribute.KeyValue{
		attribute.Int64("user_id", u.ID),
		attribute.Bool("purge_requested", purge),
		attribute.Bool("user_is_org", u.IsOrganization()),
		attribute.Bool("user_is_admin_before", u.IsAdmin),
		attribute.Bool("user_is_active_before", u.IsActive),
	}
	if u.IsAdmin {
		attrs = append(attrs, attribute.Int64("admins_before", countAdmins(ctx)))
	}
	ctx, span := tracer.Start(ctx, "user_delete", trace.WithAttributes(attrs...))
	outcome := "failed"
	defer func() {
		if outcome == "deleted" {
			userLeft, _ := db.GetEngine(ctx).ID(u.ID).Exist(new(user_model.User))
			reposLeft, _ := db.GetEngine(ctx).Where("owner_id = ?", u.ID).Count(new(repo_model.Repository))
			orgsLeft, _ := db.GetEngine(ctx).Where("uid = ?", u.ID).Count(new(organization.OrgUser))
			span.SetAttributes(
				attribute.Bool("user_left", userLeft),
				attribute.Int64("repos_left", reposLeft),
				attribute.Int64("org_memberships_left", orgsLeft),
			)
		}
		span.SetAttributes(attribute.String("outcome", outcome))
		if strings.HasPrefix(outcome, "refused_") {
			endSpan(span, nil)
			return
		}
		endSpan(span, err)
	}()
	if u.IsOrganization() {
		outcome = "refused_is_org"
		return fmt.Errorf("%s is an organization not a user", u.Name)
	}

	if u.IsActive && user_model.IsLastAdminUser(ctx, u) {
		outcome = "refused_last_admin"
		return user_model.ErrDeleteLastAdminUser{UID: u.ID}
	}

	if purge {
		// Disable the user first
		// NOTE: This is deliberately not within a transaction as it must disable the user immediately to prevent any further action by the user to be purged.
		if err := user_model.UpdateUserCols(ctx, &user_model.User{
			ID:              u.ID,
			IsActive:        false,
			IsRestricted:    true,
			IsAdmin:         false,
			ProhibitLogin:   true,
			Passwd:          "",
			Salt:            "",
			PasswdHashAlgo:  "",
			MaxRepoCreation: 0,
		}, "is_active", "is_restricted", "is_admin", "prohibit_login", "max_repo_creation", "passwd", "salt", "passwd_hash_algo"); err != nil {
			return fmt.Errorf("unable to disable user: %s[%d] prior to purge. UpdateUserCols: %w", u.Name, u.ID, err)
		}

		// Force any logged in sessions to log out
		// FIXME: We also need to tell the session manager to log them out too.
		websocket_service.PublishLogout(u.ID, "")

		// Delete all repos belonging to this user
		// Now this is not within a transaction because there are internal transactions within the DeleteRepository
		// BUT: the db will still be consistent even if a number of repos have already been deleted.
		// And in fact we want to capture any repositories that are being created in other transactions in the meantime
		//
		// An alternative option here would be write a DeleteAllRepositoriesForUserID function which would delete all of the repos
		// but such a function would likely get out of date
		err := repo_service.DeleteOwnerRepositoriesDirectly(ctx, u)
		if err != nil {
			return err
		}

		// Remove from Organizations and delete last owner organizations
		// Now this is not within a transaction because there are internal transactions within the DeleteOrganization
		// BUT: the db will still be consistent even if a number of organizations memberships and organizations have already been deleted
		// And in fact we want to capture any organization additions that are being created in other transactions in the meantime
		//
		// An alternative option here would be write a function which would delete all organizations but it seems
		// but such a function would likely get out of date
		for {
			orgs, err := db.Find[organization.Organization](ctx, organization.FindOrgOptions{
				ListOptions: db.ListOptions{
					PageSize: repo_model.RepositoryListDefaultPageSize,
					Page:     1,
				},
				UserID:            u.ID,
				IncludeVisibility: structs.VisibleTypePrivate,
			})
			if err != nil {
				return fmt.Errorf("unable to find org list for %s[%d]. Error: %w", u.Name, u.ID, err)
			}
			if len(orgs) == 0 {
				break
			}
			for _, org := range orgs {
				if err := org_service.RemoveOrgUser(ctx, org, u); err != nil {
					if organization.IsErrLastOrgOwner(err) {
						err = org_service.DeleteOrganization(ctx, org, true)
						if err != nil {
							return fmt.Errorf("unable to delete organization %d: %w", org.ID, err)
						}
					}
					if err != nil {
						return fmt.Errorf("unable to remove user %s[%d] from org %s[%d]. Error: %w", u.Name, u.ID, org.Name, org.ID, err)
					}
				}
			}
		}

		// Delete Packages
		if setting.Packages.Enabled {
			if _, err := packages.RemoveAllPackages(ctx, u.ID); err != nil {
				return err
			}
		}
	}

	if err := db.WithTx(ctx, func(ctx context.Context) error {
		// Note: A user owns any repository or belongs to any organization
		//	cannot perform delete operation. This causes a race with the purge above
		//  however consistency requires that we ensure that this is the case

		// Check ownership of repository.
		count, err := repo_model.CountRepositories(ctx, repo_model.CountRepositoryOptions{OwnerID: u.ID})
		if err != nil {
			return fmt.Errorf("GetRepositoryCount: %w", err)
		} else if count > 0 {
			outcome = "refused_owns_repos"
			return repo_model.ErrUserOwnRepos{UID: u.ID}
		}

		// Check membership of organization.
		count, err = organization.GetOrganizationCount(ctx, u)
		if err != nil {
			return fmt.Errorf("GetOrganizationCount: %w", err)
		} else if count > 0 {
			outcome = "refused_has_orgs"
			return organization.ErrUserHasOrgs{UID: u.ID}
		}

		// Check ownership of packages.
		if ownsPackages, err := packages_model.HasOwnerPackages(ctx, u.ID); err != nil {
			return fmt.Errorf("HasOwnerPackages: %w", err)
		} else if ownsPackages {
			outcome = "refused_owns_packages"
			return packages_model.ErrUserOwnPackages{UID: u.ID}
		}

		if err := deleteUser(ctx, u, purge); err != nil {
			return fmt.Errorf("DeleteUser: %w", err)
		}

		// Finally delete any unlinked attachments, this will also delete the attached files
		if err := deleteUserUnlinkedAttachments(ctx, u); err != nil {
			return fmt.Errorf("deleteUserUnlinkedAttachments: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}

	if err := asymkey_service.RewriteAllPublicKeys(ctx); err != nil {
		return err
	}
	if err := asymkey_service.RewriteAllPrincipalKeys(ctx); err != nil {
		return err
	}

	// Note: There are something just cannot be roll back, so just keep error logs of those operations.
	path := gitrepo.UserLocalPath(u.Name)
	if err := util.RemoveAllWithRetry(path); err != nil {
		err = fmt.Errorf("failed to RemoveAll %s: %w", path, err)
		_ = system_model.CreateNotice(ctx, system_model.NoticeTask, fmt.Sprintf("delete user '%s': %v", u.Name, err))
	}

	if u.Avatar != "" {
		avatarPath := u.CustomAvatarRelativePath()
		if err := storage.Avatars.Delete(avatarPath); err != nil {
			err = fmt.Errorf("failed to remove %s: %w", avatarPath, err)
			_ = system_model.CreateNotice(ctx, system_model.NoticeTask, fmt.Sprintf("delete user '%s': %v", u.Name, err))
		}
	}

	audit.Record(ctx, audit_model.UserDelete, u)

	outcome = "deleted"
	return nil
}

func deleteUserUnlinkedAttachments(ctx context.Context, u *user_model.User) error {
	attachments, err := repo_model.GetUnlinkedAttachmentsByUserID(ctx, u.ID)
	if err != nil {
		return fmt.Errorf("GetUnlinkedAttachmentsByUserID: %w", err)
	}
	for _, attach := range attachments {
		if err := repo_model.DeleteAttachment(ctx, attach, true); err != nil {
			return fmt.Errorf("DeleteAttachment ID[%d]: %w", attach.ID, err)
		}
	}
	return nil
}

// DeleteInactiveUsers deletes all inactive users and their email addresses.
func DeleteInactiveUsers(ctx context.Context, olderThan time.Duration) (err error) {
	ctx, span := tracer.Start(ctx, "user_delete_inactive", trace.WithAttributes(
		attribute.Int64("older_than_seconds", int64(olderThan.Seconds())),
	))
	outcome := "failed"
	var found, deleted, skipped int
	defer func() {
		span.SetAttributes(
			attribute.String("outcome", outcome),
			attribute.Int64("users_found", int64(found)),
			attribute.Int64("users_deleted", int64(deleted)),
			attribute.Int64("users_skipped", int64(skipped)),
		)
		endSpan(span, err)
	}()
	inactiveUsers, err := user_model.GetInactiveUsers(ctx, olderThan)
	if err != nil {
		return err
	}
	found = len(inactiveUsers)

	// FIXME: should only update authorized_keys file once after all deletions.
	for _, u := range inactiveUsers {
		if err = DeleteUser(ctx, u, false); err != nil {
			// Ignore inactive users that were ever active but then were set inactive by admin
			if repo_model.IsErrUserOwnRepos(err) || organization.IsErrUserHasOrgs(err) || packages_model.IsErrUserOwnPackages(err) {
				log.Warn("Inactive user %q has repositories, organizations or packages, skipping deletion: %v", u.Name, err)
				skipped++
				continue
			}
			select {
			case <-ctx.Done():
				outcome = "cancelled"
				return db.ErrCancelledf("when deleting inactive user %q", u.Name)
			default:
				return err
			}
		}
		deleted++
	}
	err = nil
	outcome = "done"
	return nil // TODO: there could be still inactive users left, and the number would increase gradually
}
