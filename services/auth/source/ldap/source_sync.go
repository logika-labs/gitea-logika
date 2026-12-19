// Copyright 2021 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package ldap

import (
	"context"
	"fmt"
	"strings"

	asymkey_model "gitea.dev/models/asymkey"
	audit_model "gitea.dev/models/audit"
	"gitea.dev/models/db"
	"gitea.dev/models/organization"
	user_model "gitea.dev/models/user"
	auth_module "gitea.dev/modules/auth"
	"gitea.dev/modules/container"
	"gitea.dev/modules/log"
	"gitea.dev/modules/optional"
	asymkey_service "gitea.dev/services/asymkey"
	"gitea.dev/services/audit"
	source_service "gitea.dev/services/auth/source"
	user_service "gitea.dev/services/user"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// Sync causes this ldap source to synchronize its users with the db
func (source *Source) Sync(ctx context.Context, updateExisting bool) (err error) {
	log.Trace("Doing: SyncExternalUsers[%s]", source.AuthSource.Name)

	ctx, span := tracer.Start(ctx, "ldap_sync", trace.WithAttributes(
		attribute.Int64("auth_source_id", source.AuthSource.ID),
		attribute.Bool("update_existing", updateExisting),
		attribute.Bool("ldap_allow_deactivate_all", source.AllowDeactivateAll),
	))
	outcome := "failed"
	var localUsers, entriesFound, usersCreated, usersCreateFailed, usersUpdated, usersUpdateFailed, usersDeactivated, usersDeactivateFailed, usersKept int
	defer func() {
		span.SetAttributes(
			attribute.String("outcome", outcome),
			attribute.Int64("ldap_local_users", int64(localUsers)),
			attribute.Int64("ldap_entries_found", int64(entriesFound)),
			attribute.Int64("ldap_users_created", int64(usersCreated)),
			attribute.Int64("ldap_users_create_failed", int64(usersCreateFailed)),
			attribute.Int64("ldap_users_updated", int64(usersUpdated)),
			attribute.Int64("ldap_users_update_failed", int64(usersUpdateFailed)),
			attribute.Int64("ldap_users_deactivated", int64(usersDeactivated)),
			attribute.Int64("ldap_users_deactivate_failed", int64(usersDeactivateFailed)),
			attribute.Int64("ldap_users_kept_active", int64(usersKept)),
		)
		spanErr := err
		if spanErr == nil && (outcome == "skipped_search_failed" || usersCreateFailed+usersUpdateFailed+usersDeactivateFailed > 0) {
			spanErr = fmt.Errorf("ldap sync of source %d: %s, %d creates, %d updates, %d deactivations failed", source.AuthSource.ID, outcome, usersCreateFailed, usersUpdateFailed, usersDeactivateFailed)
		}
		endSpan(span, spanErr)
	}()

	// everything this sync changes is attributed to the authentication source,
	// not to a signed-in user
	ctx = audit.WithDoer(ctx, user_model.NewAuthSourceUser())

	isAttributeSSHPublicKeySet := strings.TrimSpace(source.AttributeSSHPublicKey) != ""
	var sshKeysNeedUpdate bool

	// Find all users with this login type - FIXME: Should this be an iterator?
	users, err := user_model.GetUsersBySource(ctx, source.AuthSource)
	if err != nil {
		log.Error("SyncExternalUsers: %v", err)
		return err
	}
	localUsers = len(users)
	select {
	case <-ctx.Done():
		log.Warn("SyncExternalUsers: Cancelled before update of %s", source.AuthSource.Name)
		outcome = "cancelled"
		return db.ErrCancelledf("Before update of %s", source.AuthSource.Name)
	default:
	}

	usernameUsers := make(map[string]*user_model.User, len(users))
	mailUsers := make(map[string]*user_model.User, len(users))
	keepActiveUsers := make(container.Set[int64])

	for _, u := range users {
		usernameUsers[u.LowerName] = u
		mailUsers[strings.ToLower(u.Email)] = u
	}

	sr, err := source.SearchEntries()
	if err != nil {
		log.Error("SyncExternalUsers LDAP source failure [%s], skipped", source.AuthSource.Name)
		span.RecordError(err)
		outcome = "skipped_search_failed"
		return nil
	}
	entriesFound = len(sr)

	if len(sr) == 0 {
		if !source.AllowDeactivateAll {
			log.Error("LDAP search found no entries but did not report an error. Refusing to deactivate all users")
			outcome = "skipped_no_entries"
			return nil
		}
		log.Warn("LDAP search found no entries but did not report an error. All users will be deactivated as per settings")
	}

	orgCache := make(map[string]*organization.Organization)
	teamCache := make(map[string]*organization.Team)

	groupTeamMapping, err := auth_module.UnmarshalGroupTeamMapping(source.GroupTeamMap)
	if err != nil {
		return err
	}

	for _, su := range sr {
		select {
		case <-ctx.Done():
			log.Warn("SyncExternalUsers: Cancelled at update of %s before completed update of users", source.AuthSource.Name)
			// Rewrite authorized_keys file if LDAP Public SSH Key attribute is set and any key was added or removed
			if sshKeysNeedUpdate {
				err = asymkey_service.RewriteAllPublicKeys(ctx)
				if err != nil {
					log.Error("RewriteAllPublicKeys: %v", err)
				}
			}
			outcome = "cancelled"
			return db.ErrCancelledf("During update of %s before completed update of users", source.AuthSource.Name)
		default:
		}
		if su.Username == "" && su.Mail == "" {
			continue
		}

		var usr *user_model.User
		if su.Username != "" {
			usr = usernameUsers[su.LowerName]
		}
		if usr == nil && su.Mail != "" {
			usr = mailUsers[strings.ToLower(su.Mail)]
		}

		if usr != nil {
			keepActiveUsers.Add(usr.ID)
		} else if su.Username == "" {
			// we cannot create the user if su.Username is empty
			continue
		}

		if su.Mail == "" {
			su.Mail = su.Username + "@localhost.local"
		}

		fullName := composeFullName(su.Name, su.Surname, su.Username)
		// If no existing user found, create one
		if usr == nil {
			log.Trace("SyncExternalUsers[%s]: Creating user %s", source.AuthSource.Name, su.Username)

			usr = &user_model.User{
				LowerName:   su.LowerName,
				Name:        su.Username,
				FullName:    fullName,
				LoginType:   source.AuthSource.Type,
				LoginSource: source.AuthSource.ID,
				LoginName:   su.Username,
				Email:       su.Mail,
				IsAdmin:     su.IsAdmin,
			}
			overwriteDefault := &user_model.CreateUserOverwriteOptions{
				IsRestricted: optional.Some(su.IsRestricted),
				IsActive:     optional.Some(true),
			}

			err = user_model.CreateUser(ctx, usr, &user_model.Meta{}, overwriteDefault)
			if err != nil {
				log.Error("SyncExternalUsers[%s]: Error creating user %s: %v", source.AuthSource.Name, su.Username, err)
				usersCreateFailed++
			} else {
				usersCreated++
				audit.Record(ctx, audit_model.UserCreate, usr)
			}

			if err == nil && isAttributeSSHPublicKeySet {
				log.Trace("SyncExternalUsers[%s]: Adding LDAP Public SSH Keys for user %s", source.AuthSource.Name, usr.Name)
				if asymkey_model.AddPublicKeysBySource(ctx, usr, source.AuthSource, su.SSHPublicKey, source.SSHKeysAreVerified) {
					sshKeysNeedUpdate = true
				}
			}

			if err == nil && source.AttributeAvatar != "" {
				_ = user_service.UploadAvatar(ctx, usr, su.Avatar)
			}
		} else if updateExisting {
			// Synchronize SSH Public Key if that attribute is set
			if isAttributeSSHPublicKeySet && asymkey_model.SynchronizePublicKeys(ctx, usr, source.AuthSource, su.SSHPublicKey, source.SSHKeysAreVerified) {
				sshKeysNeedUpdate = true
			}

			// Check if user data has changed
			if (source.AdminFilter != "" && usr.IsAdmin != su.IsAdmin) ||
				(source.RestrictedFilter != "" && usr.IsRestricted != su.IsRestricted) ||
				!strings.EqualFold(usr.Email, su.Mail) ||
				usr.FullName != fullName ||
				!usr.IsActive {
				log.Trace("SyncExternalUsers[%s]: Updating user %s", source.AuthSource.Name, usr.Name)

				opts := &user_service.UpdateOptions{
					FullName: optional.Some(fullName),
					IsActive: optional.Some(true),
				}
				if source.AdminFilter != "" {
					opts.IsAdmin = user_service.UpdateOptionFieldFromSync(su.IsAdmin)
				}
				// Change existing restricted flag only if RestrictedFilter option is set
				if !su.IsAdmin && source.RestrictedFilter != "" {
					opts.IsRestricted = optional.Some(su.IsRestricted)
				}

				updateFailed := false
				if err := user_service.UpdateUser(ctx, usr, opts); err != nil {
					log.Error("SyncExternalUsers[%s]: Error updating user %s: %v", source.AuthSource.Name, usr.Name, err)
					updateFailed = true
				}

				if err := user_service.ReplacePrimaryEmailAddress(ctx, usr, su.Mail); err != nil {
					log.Error("SyncExternalUsers[%s]: Error updating user %s primary email %s: %v", source.AuthSource.Name, usr.Name, su.Mail, err)
					updateFailed = true
				}
				if updateFailed {
					usersUpdateFailed++
				} else {
					usersUpdated++
				}
			}

			if source.AttributeAvatar != "" {
				if len(su.Avatar) > 0 && usr.IsUploadAvatarChanged(su.Avatar) {
					log.Trace("SyncExternalUsers[%s]: Uploading new avatar for %s", source.AuthSource.Name, usr.Name)
					_ = user_service.UploadAvatar(ctx, usr, su.Avatar)
				}
			}
		}
		// Synchronize LDAP groups with organization and team memberships
		if source.GroupsEnabled && (source.GroupTeamMap != "" || source.GroupTeamMapRemoval) {
			if err := source_service.SyncGroupsToTeamsCached(ctx, usr, su.Groups, groupTeamMapping, source.GroupTeamMapRemoval, orgCache, teamCache); err != nil {
				log.Error("SyncGroupsToTeamsCached: %v", err)
			}
		}
	}

	// Rewrite authorized_keys file if LDAP Public SSH Key attribute is set and any key was added or removed
	if sshKeysNeedUpdate {
		err = asymkey_service.RewriteAllPublicKeys(ctx)
		if err != nil {
			log.Error("RewriteAllPublicKeys: %v", err)
		}
	}

	select {
	case <-ctx.Done():
		log.Warn("SyncExternalUsers: Cancelled during update of %s before delete users", source.AuthSource.Name)
		outcome = "cancelled"
		return db.ErrCancelledf("During update of %s before delete users", source.AuthSource.Name)
	default:
	}

	usersKept = len(keepActiveUsers)
	// Deactivate users not present in LDAP
	if updateExisting {
		for _, usr := range users {
			if keepActiveUsers.Contains(usr.ID) {
				continue
			}

			log.Trace("SyncExternalUsers[%s]: Deactivating user %s", source.AuthSource.Name, usr.Name)

			opts := &user_service.UpdateOptions{
				IsActive: optional.Some(false),
			}
			if err := user_service.UpdateUser(ctx, usr, opts); err != nil {
				log.Error("SyncExternalUsers[%s]: Error deactivating user %s: %v", source.AuthSource.Name, usr.Name, err)
				usersDeactivateFailed++
			} else {
				usersDeactivated++
			}
		}
	}
	outcome = "done"
	return nil
}
