// Copyright 2021 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package auth

import (
	"context"
	"errors"
	"strings"

	"gitea.dev/models/auth"
	"gitea.dev/models/db"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/log"
	"gitea.dev/modules/optional"
	"gitea.dev/services/auth/source/oauth2"
	"gitea.dev/services/auth/source/smtp"

	_ "gitea.dev/services/auth/source/db"   // register the sources (and below)
	_ "gitea.dev/services/auth/source/ldap" // register the ldap source
	_ "gitea.dev/services/auth/source/pam"  // register the pam source
	_ "gitea.dev/services/auth/source/sspi" // register the sspi source

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"xorm.io/builder"
)

// UserSignIn validates user name and password.
func UserSignIn(ctx context.Context, username, password string) (_ *user_model.User, _ *auth.Source, err error) {
	loginKind := "name"
	if strings.Contains(username, "@") {
		loginKind = "email"
	}
	ctx, span := tracer.Start(ctx, "auth_password_signin", trace.WithAttributes(
		attribute.String("login_name_kind", loginKind),
		attribute.Int64("password_length", int64(len(password))),
	))
	outcome := "failed"
	defer func() {
		var spanErr error
		if err != nil {
			if refusal := signInRefusal(err); refusal != "" {
				outcome = refusal
			} else if errors.Is(err, oauth2.ErrAuthSourceNotActivated) {
				outcome = "refused_source_inactive"
			} else {
				spanErr = err
			}
		}
		span.SetAttributes(attribute.String("outcome", outcome))
		endSpan(span, spanErr)
	}()
	signedIn := func(u *user_model.User, source *auth.Source) (*user_model.User, *auth.Source, error) {
		outcome = "signed_in"
		span.SetAttributes(
			attribute.Int64("actor_id", u.ID),
			attribute.Bool("actor_prohibit_login", u.ProhibitLogin),
			attribute.String("actor_user_type", userTypeName(u)),
			attribute.Int64("auth_source_id", source.ID),
			attribute.Int64("auth_source_type", int64(source.Type)),
			attribute.Bool("auth_source_active", source.IsActive),
		)
		return u, source, nil
	}

	var user *user_model.User
	isEmail := false
	if strings.Contains(username, "@") {
		isEmail = true
		// check same email
		emailAddress, has, err := db.Get[user_model.EmailAddress](ctx, builder.Eq{"lower_email": strings.ToLower(strings.TrimSpace(username))})
		if err != nil {
			return nil, nil, err
		}
		if has {
			span.SetAttributes(attribute.Bool("email_activated", emailAddress.IsActivated))
			if !emailAddress.IsActivated {
				return nil, nil, user_model.ErrEmailAddressNotExist{
					Email: username,
				}
			}
			user = &user_model.User{ID: emailAddress.UID}
		}
	} else {
		trimmedUsername := strings.TrimSpace(username)
		if len(trimmedUsername) == 0 {
			return nil, nil, user_model.ErrUserNotExist{Name: username}
		}

		user = &user_model.User{LowerName: strings.ToLower(trimmedUsername)}
	}

	if user != nil {
		var hasUser bool
		var err error
		if user.ID > 0 {
			user, err = user_model.GetUserByID(ctx, user.ID)
			if err != nil && !user_model.IsErrUserNotExist(err) {
				return nil, nil, err
			}
			if user != nil && user.Type != user_model.UserTypeIndividual {
				return nil, nil, user_model.ErrUserNotExist{Name: username}
			}
			hasUser = user != nil
		} else if user.LowerName != "" {
			user, err = user_model.GetIndividualUserByName(ctx, user.LowerName)
			if err != nil && !user_model.IsErrUserNotExist(err) {
				return nil, nil, err
			}
			hasUser = user != nil
		}
		span.SetAttributes(attribute.Bool("local_user_found", hasUser))

		if hasUser {
			source, err := auth.GetSourceByID(ctx, user.LoginSource)
			if err != nil {
				return nil, nil, err
			}
			span.SetAttributes(
				attribute.Int64("auth_source_id", source.ID),
				attribute.Int64("auth_source_type", int64(source.Type)),
				attribute.Bool("auth_source_active", source.IsActive),
			)

			if !source.IsActive {
				return nil, nil, oauth2.ErrAuthSourceNotActivated
			}

			authenticator, ok := source.Cfg.(PasswordAuthenticator)
			if !ok {
				return nil, nil, smtp.ErrUnsupportedLoginType
			}

			user, err := sourceAuthenticate(ctx, source, authenticator, user, user.LoginName, password)
			if err != nil {
				return nil, nil, err
			}

			// WARN: DON'T check user.IsActive, that will be checked on reqSign so that
			// user could be hint to resend confirm email.
			if user.ProhibitLogin {
				span.SetAttributes(attribute.Bool("actor_prohibit_login", true))
				return nil, nil, user_model.ErrUserProhibitLogin{UID: user.ID, Name: user.Name}
			}

			return signedIn(user, source)
		}
	}

	sources, err := db.Find[auth.Source](ctx, auth.FindSourcesOptions{
		IsActive: optional.Some(true),
	})
	if err != nil {
		return nil, nil, err
	}

	sourcesTried := 0
	defer func() { span.SetAttributes(attribute.Int64("sources_tried", int64(sourcesTried))) }()
	for _, source := range sources {
		if !source.IsActive {
			// don't try to authenticate non-active sources
			continue
		}

		authenticator, ok := source.Cfg.(PasswordAuthenticator)
		if !ok {
			continue
		}

		sourcesTried++
		authUser, err := sourceAuthenticate(ctx, source, authenticator, nil, username, password)

		if err == nil {
			switch {
			case !authUser.IsIndividual():
				err = user_model.ErrUserNotExist{Name: username}
			case authUser.ProhibitLogin:
				err = user_model.ErrUserProhibitLogin{UID: authUser.ID, Name: authUser.Name}
			default:
				return signedIn(authUser, source)
			}
		}

		if user_model.IsErrUserNotExist(err) {
			log.Debug("Failed to login '%s' via '%s': %v", username, source.Name, err)
		} else {
			log.Warn("Failed to login '%s' via '%s': %v", username, source.Name, err)
		}
	}

	if isEmail {
		return nil, nil, user_model.ErrEmailAddressNotExist{Email: username}
	}

	return nil, nil, user_model.ErrUserNotExist{Name: username}
}

// sourceAuthenticate checks a password against one authentication source, which may call out to LDAP, SMTP or PAM.
func sourceAuthenticate(ctx context.Context, source *auth.Source, authenticator PasswordAuthenticator, user *user_model.User, login, password string) (_ *user_model.User, err error) {
	var userIDBefore int64
	if user != nil {
		userIDBefore = user.ID
	}
	ctx, span := tracer.Start(ctx, "auth_password_signin.source_authenticate", trace.WithAttributes(
		attribute.Int64("auth_source_id", source.ID),
		attribute.Int64("auth_source_type", int64(source.Type)),
		attribute.Int64("local_user_id", userIDBefore),
	))
	outcome := "failed"
	defer func() {
		var spanErr error
		if err != nil {
			if refusal := signInRefusal(err); refusal != "" {
				outcome = refusal
			} else {
				spanErr = err
			}
		}
		span.SetAttributes(attribute.String("outcome", outcome))
		endSpan(span, spanErr)
	}()
	authUser, err := authenticator.Authenticate(ctx, user, login, password)
	if err != nil {
		return authUser, err
	}
	outcome = "authenticated"
	span.SetAttributes(attribute.Int64("user_id", authUser.ID))
	return authUser, nil
}
