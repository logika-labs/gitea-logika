// Copyright 2021 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package ldap

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	asymkey_model "gitea.dev/models/asymkey"
	audit_model "gitea.dev/models/audit"
	"gitea.dev/models/auth"
	user_model "gitea.dev/models/user"
	auth_module "gitea.dev/modules/auth"
	"gitea.dev/modules/log"
	"gitea.dev/modules/optional"
	asymkey_service "gitea.dev/services/asymkey"
	"gitea.dev/services/audit"
	source_service "gitea.dev/services/auth/source"
	user_service "gitea.dev/services/user"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// Authenticate queries if login/password is valid against the LDAP directory pool,
// and create a local user if success when enabled.
func (source *Source) Authenticate(ctx context.Context, user *user_model.User, userName, password string) (_ *user_model.User, err error) {
	ctx = audit.WithDoer(ctx, user_model.NewAuthSourceUser())

	ctx, span := tracer.Start(ctx, "ldap_authenticate", trace.WithAttributes(
		attribute.Int64("auth_source_id", source.AuthSource.ID),
		attribute.Bool("ldap_admin_filter_set", source.AdminFilter != ""),
		attribute.Bool("ldap_restricted_filter_set", source.RestrictedFilter != ""),
		attribute.Bool("ldap_restricted_filter_wildcard", source.RestrictedFilter == "*"),
		attribute.Bool("ldap_group_filter_set", source.GroupsEnabled && source.GroupFilter != ""),
		attribute.Bool("ldap_direct_bind", source.AuthSource.Type == auth.DLDAP),
		attribute.Int64("password_length", int64(utf8.RuneCountInString(password))),
	))
	outcome := "failed"
	var adminFlagSynced, searchFailed bool
	defer func() {
		span.SetAttributes(attribute.String("outcome", outcome))
		if strings.HasPrefix(outcome, "refused_") || searchFailed {
			endSpan(span, nil)
			return
		}
		if err == nil && user != nil {
			span.SetAttributes(
				attribute.Int64("user_id", user.ID),
				attribute.Bool("user_is_admin_after", user.IsAdmin),
				attribute.Bool("user_is_restricted_after", user.IsRestricted),
				attribute.Bool("ldap_admin_flag_synced", adminFlagSynced),
			)
		}
		endSpan(span, err)
	}()

	loginName := userName
	if user != nil {
		loginName = user.LoginName
	}
	span.SetAttributes(
		attribute.String("login_name_kind", loginNameKind(loginName)),
		attribute.Bool("ldap_login_name_from_account", user != nil),
	)
	sr, searched := source.searchEntryTraced(loginName, password, source.AuthSource.Type == auth.DLDAP)
	span.SetAttributes(
		attribute.Int64("ldap_bind_result_code", int64(searched.bindResultCode)),
		attribute.Int64("ldap_user_entries_found", int64(searched.userEntries)),
		attribute.Int64("ldap_groups_found", int64(searched.groupsFound)),
		attribute.Bool("ldap_groups_search_failed", searched.groupsSearchFailed),
	)
	if sr == nil {
		// User is not in LDAP database, or password is invalid (direct bind)
		outcome = searched.reason
		notExist := user_model.ErrUserNotExist{Name: loginName, ExtraMsg: "not in LDAP database or invalid password"}
		if !strings.HasPrefix(outcome, "refused_") {
			// a directory or configuration failure the user sees as a wrong password
			searchFailed = true
			span.RecordError(fmt.Errorf("ldap source %d: %s", source.AuthSource.ID, outcome))
			span.SetStatus(codes.Error, outcome)
		}
		return nil, notExist
	}
	span.SetAttributes(
		attribute.Bool("ldap_is_admin", sr.IsAdmin),
		attribute.Bool("ldap_is_restricted", sr.IsRestricted),
		attribute.Int64("ldap_admin_entries_found", int64(searched.adminEntries)),
		attribute.Bool("ldap_admin_search_failed", searched.adminSearchFailed),
		attribute.Int64("ldap_restricted_entries_found", int64(searched.restrictedEntries)),
		attribute.Bool("ldap_restricted_search_failed", searched.restrictedFailed),
	)
	// Fallback.
	// FIXME: this fallback would cause problems when the "Username" attribute is not set and a user inputs their email.
	// In this case, the email would be used as the username, and will cause the "CreateUser" failure for the first login.
	if sr.Username == "" {
		if strings.Contains(userName, "@") {
			log.Error("No username in search result (Username Attribute is not set properly?), using email as username might cause problems")
		}
		sr.Username = userName
	}
	if sr.Mail == "" {
		sr.Mail = sr.Username + "@localhost.local"
	}
	isAttributeSSHPublicKeySet := strings.TrimSpace(source.AttributeSSHPublicKey) != ""

	// Update User admin flag if exist
	if isExist, err := user_model.IsUserExist(ctx, 0, sr.Username); err != nil {
		return nil, err
	} else if isExist {
		if user == nil {
			user, err = user_model.GetUserByName(ctx, sr.Username)
			if err != nil {
				return nil, err
			}
		}
		if user != nil {
			span.SetAttributes(
				attribute.Bool("user_is_admin_before", user.IsAdmin),
				attribute.Bool("user_prohibit_login", user.ProhibitLogin),
			)
		}
		if user != nil && !user.ProhibitLogin {
			adminFlagSynced = source.AdminFilter != ""
			opts := &user_service.UpdateOptions{}
			if source.AdminFilter != "" && user.IsAdmin != sr.IsAdmin {
				// Change existing admin flag only if AdminFilter option is set
				opts.IsAdmin = user_service.UpdateOptionFieldFromSync(sr.IsAdmin)
			}
			if !sr.IsAdmin && source.RestrictedFilter != "" && user.IsRestricted != sr.IsRestricted {
				// Change existing restricted flag only if RestrictedFilter option is set
				opts.IsRestricted = optional.Some(sr.IsRestricted)
			}
			if opts.IsAdmin.Has() || opts.IsRestricted.Has() {
				if err := user_service.UpdateUser(ctx, user, opts); err != nil {
					return nil, err
				}
			}
		}
	}

	if user != nil {
		if isAttributeSSHPublicKeySet && asymkey_model.SynchronizePublicKeys(ctx, user, source.AuthSource, sr.SSHPublicKey, source.SSHKeysAreVerified) {
			if err := asymkey_service.RewriteAllPublicKeys(ctx); err != nil {
				return user, err
			}
		}
	} else {
		user = &user_model.User{
			LowerName:   strings.ToLower(sr.Username),
			Name:        sr.Username,
			FullName:    composeFullName(sr.Name, sr.Surname, sr.Username),
			Email:       sr.Mail,
			LoginType:   source.AuthSource.Type,
			LoginSource: source.AuthSource.ID,
			LoginName:   userName,
			IsAdmin:     sr.IsAdmin,
		}
		overwriteDefault := &user_model.CreateUserOverwriteOptions{
			IsRestricted: optional.Some(sr.IsRestricted),
			IsActive:     optional.Some(true),
		}

		err := user_model.CreateUser(ctx, user, &user_model.Meta{}, overwriteDefault)
		if err != nil {
			return user, err
		}
		span.SetAttributes(attribute.Bool("user_created", true))
		adminFlagSynced = true

		audit.Record(ctx, audit_model.UserCreate, user)

		if isAttributeSSHPublicKeySet && asymkey_model.AddPublicKeysBySource(ctx, user, source.AuthSource, sr.SSHPublicKey, source.SSHKeysAreVerified) {
			if err := asymkey_service.RewriteAllPublicKeys(ctx); err != nil {
				return user, err
			}
		}
		if source.AttributeAvatar != "" {
			_ = user_service.UploadAvatar(ctx, user, sr.Avatar)
		}
	}

	if source.GroupsEnabled && (source.GroupTeamMap != "" || source.GroupTeamMapRemoval) {
		groupTeamMapping, err := auth_module.UnmarshalGroupTeamMapping(source.GroupTeamMap)
		if err != nil {
			return user, err
		}
		if err := source_service.SyncGroupsToTeams(ctx, user, sr.Groups, groupTeamMapping, source.GroupTeamMapRemoval); err != nil {
			return user, err
		}
	}

	outcome = "authenticated"
	return user, nil
}
