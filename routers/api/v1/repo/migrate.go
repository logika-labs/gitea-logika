// Copyright 2020 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	gocontext "context"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"gitea.dev/models/db"
	"gitea.dev/models/organization"
	"gitea.dev/models/perm"
	access_model "gitea.dev/models/perm/access"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/git"
	"gitea.dev/modules/git/gitcmd"
	"gitea.dev/modules/graceful"
	"gitea.dev/modules/lfs"
	"gitea.dev/modules/log"
	base "gitea.dev/modules/migration"
	"gitea.dev/modules/setting"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/util"
	"gitea.dev/modules/web"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/context"
	"gitea.dev/services/convert"
	"gitea.dev/services/migrations"
	notify_service "gitea.dev/services/notify"
	repo_service "gitea.dev/services/repository"

	"go.opentelemetry.io/otel/attribute"
)

// Migrate migrate remote git repository to gitea
func Migrate(ctx *context.APIContext) {
	// swagger:operation POST /repos/migrate repository repoMigrate
	// ---
	// summary: Migrate a remote git repository
	// consumes:
	// - application/json
	// produces:
	// - application/json
	// parameters:
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/MigrateRepoOptions"
	// responses:
	//   "201":
	//     "$ref": "#/responses/Repository"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "409":
	//     description: The repository with the same name already exists.
	//   "422":
	//     "$ref": "#/responses/validationError"
	span := utils.StartAPISpan(ctx, "api_repo_migrate")
	defer span.End()

	form := web.GetForm[*api.MigrateRepoOptions](ctx)

	// get repoOwner
	var (
		repoOwner *user_model.User
		err       error
	)
	if len(form.RepoOwner) != 0 {
		repoOwner, err = user_model.GetUserByName(ctx, form.RepoOwner)
	} else if form.RepoOwnerID != 0 {
		repoOwner, err = user_model.GetUserByID(ctx, form.RepoOwnerID)
	} else {
		repoOwner = ctx.Doer
	}
	if err != nil {
		if user_model.IsErrUserNotExist(err) {
			span.Outcome("refused_owner_not_found")
			ctx.APIError(http.StatusUnprocessableEntity, err.Error())
		} else {
			ctx.APIErrorInternal(err)
		}
		return
	}
	span.LogAPIAttrs(attribute.Int64("owner_id", repoOwner.ID), attribute.Bool("owner_is_org", repoOwner.IsOrganization()),
		attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin), attribute.String("migrate_service", form.Service),
		attribute.Bool("migrate_mirror", form.Mirror), attribute.Bool("mirror_new_pull_disabled", setting.Mirror.DisableNewPull),
		attribute.Bool("migrations_disabled", setting.Repository.DisableMigrations), attribute.Bool("repo_private_requested", form.Private),
		attribute.Bool("force_private", setting.Repository.ForcePrivate), attribute.String("repo_name_requested", form.RepoName))

	if !ctx.Doer.IsAdmin {
		if !repoOwner.IsOrganization() && ctx.Doer.ID != repoOwner.ID {
			span.Outcome("refused_not_org")
			ctx.APIError(http.StatusForbidden, "Given user is not an organization.")
			return
		}

		if repoOwner.IsOrganization() {
			// Check ownership of organization.
			isOwner, err := organization.OrgFromUser(repoOwner).IsOwnedBy(ctx, ctx.Doer.ID)
			if err != nil {
				ctx.APIErrorInternal(err)
				return
			}
			span.LogAPIAttrs(attribute.Bool("actor_is_org_owner", isOwner))
			if !isOwner {
				span.Outcome("refused_not_org_owner")
				ctx.APIError(http.StatusForbidden, "Given user is not owner of organization.")
				return
			}
		}
	}

	remoteAddr, err := git.ParseRemoteAddr(form.CloneAddr, form.AuthUsername, form.AuthPassword)
	if err == nil {
		err = migrations.IsMigrateURLAllowed(remoteAddr, ctx.Doer)
	}
	if err != nil {
		handleRemoteAddrError(ctx, err)
		return
	}

	gitServiceType := convert.ToGitServiceType(form.Service)

	if u, err := url.Parse(remoteAddr); err == nil {
		span.LogAPIAttrs(attribute.String("migrate_clone_scheme", util.IfZero(u.Scheme, "file")))
	}

	if form.Mirror && setting.Mirror.DisableNewPull {
		span.Outcome("refused_new_pull_mirrors_disabled")
		ctx.APIError(http.StatusForbidden, "the site administrator has disabled the creation of new pull mirrors")
		return
	}

	if setting.Repository.DisableMigrations {
		span.Outcome("refused_migrations_disabled")
		ctx.APIError(http.StatusForbidden, "the site administrator has disabled migrations")
		return
	}

	form.LFS = form.LFS && setting.LFS.StartServer

	if form.LFS && len(form.LFSEndpoint) > 0 {
		ep := lfs.DetermineEndpoint("", form.LFSEndpoint)
		if ep == nil {
			ctx.APIErrorInternal(errors.New("the LFS endpoint is not valid"))
			return
		}
		err = migrations.IsMigrateURLAllowed(ep.String(), ctx.Doer)
		if err != nil {
			handleRemoteAddrError(ctx, err)
			return
		}
	}

	opts := migrations.MigrateOptions{
		OriginalURL:    form.CloneAddr,
		CloneAddr:      remoteAddr,
		RepoName:       form.RepoName,
		Description:    form.Description,
		Private:        form.Private || setting.Repository.ForcePrivate,
		Mirror:         form.Mirror,
		LFS:            form.LFS,
		LFSEndpoint:    form.LFSEndpoint,
		AuthUsername:   form.AuthUsername,
		AuthPassword:   form.AuthPassword,
		AuthToken:      form.AuthToken,
		Wiki:           form.Wiki,
		Issues:         form.Issues,
		Milestones:     form.Milestones,
		Labels:         form.Labels,
		Comments:       form.Issues || form.PullRequests,
		PullRequests:   form.PullRequests,
		Releases:       form.Releases,
		GitServiceType: gitServiceType,
		MirrorInterval: form.MirrorInterval,
	}
	if opts.Mirror {
		opts.Issues = false
		opts.Milestones = false
		opts.Labels = false
		opts.Comments = false
		opts.PullRequests = false
		opts.Releases = false
	}
	if gitServiceType == api.CodeCommitService {
		opts.AWSAccessKeyID = form.AWSAccessKeyID
		opts.AWSSecretAccessKey = form.AWSSecretAccessKey
	}

	createdRepo, err := repo_service.CreateRepositoryDirectly(ctx, ctx.Doer, repoOwner, repo_service.CreateRepoOptions{
		Name:           opts.RepoName,
		Description:    opts.Description,
		OriginalURL:    form.CloneAddr,
		GitServiceType: gitServiceType,
		IsPrivate:      opts.Private || setting.Repository.ForcePrivate,
		IsMirror:       opts.Mirror,
	}, false)
	if err != nil {
		handleMigrateError(ctx, repoOwner, err)
		return
	}

	opts.MigrateToRepoID = createdRepo.ID

	doLongTimeMigrate := func(ctx gocontext.Context, doer *user_model.User) (migratedRepo *repo_model.Repository, retErr error) {
		defer func() {
			if e := recover(); e != nil {
				log.Error("MigrateRepository panic: %v\n%s", e, log.Stack(2))
				if errDelete := repo_service.DeleteRepositoryDirectly(ctx, createdRepo.ID); errDelete != nil {
					log.Error("Unable to delete repo after MigrateRepository panic: %v", errDelete)
				}
				retErr = errors.New("MigrateRepository panic") // no idea why it would happen, just legacy code
			}
		}()

		migratedRepo, err := migrations.MigrateRepository(ctx, doer, repoOwner.Name, opts, nil)
		if err != nil {
			return nil, err
		}
		notify_service.MigrateRepository(ctx, doer, repoOwner, migratedRepo)
		return migratedRepo, nil
	}

	// use a background context, don't cancel the migration even if the client goes away
	// HammerContext doesn't seem right (from https://github.com/go-gitea/gitea/pull/9335/files)
	// There are other abuses, maybe most HammerContext abuses should be fixed together in the future.
	migratedRepo, err := doLongTimeMigrate(graceful.GetManager().HammerContext(), ctx.Doer)
	if err != nil {
		handleMigrateError(ctx, repoOwner, err)
		return
	}
	if stored, err := repo_model.GetRepositoryByID(ctx, migratedRepo.ID); err != nil {
		span.Fail(err)
	} else {
		span.LogAPIAttrs(attribute.Int64("repo_id", stored.ID), attribute.Int64("repo_owner_id_after", stored.OwnerID),
			attribute.Bool("repo_private_after", stored.IsPrivate), attribute.Bool("repo_is_mirror_after", stored.IsMirror), attribute.String("repo_name_after", stored.Name),
			attribute.Int("repo_status_after", int(stored.Status)))
	}

	ctx.JSON(http.StatusCreated, convert.ToRepo(ctx, migratedRepo, access_model.Permission{AccessMode: perm.AccessModeAdmin}))
}

func handleMigrateError(ctx *context.APIContext, repoOwner *user_model.User, err error) {
	var (
		errNameReserved          db.ErrNameReserved
		errNameCharsNotAllowed   db.ErrNameCharsNotAllowed
		errNamePatternNotAllowed db.ErrNamePatternNotAllowed
	)
	span := utils.CurrentAPISpan(ctx)
	switch {
	case repo_model.IsErrRepoAlreadyExist(err):
		span.Outcome("refused_repo_exists")
		ctx.APIError(http.StatusConflict, "The repository with the same name already exists.")
	case repo_model.IsErrRepoFilesAlreadyExist(err):
		span.Outcome("refused_repo_files_exist")
		ctx.APIError(http.StatusConflict, "Files already exist for this repository. Adopt them or delete them.")
	case migrations.IsRateLimitError(err):
		span.Outcome("refused_remote_rate_limited")
		ctx.APIError(http.StatusUnprocessableEntity, "Remote visit addressed rate limitation.")
	case migrations.IsTwoFactorAuthError(err):
		span.Outcome("refused_remote_two_factor")
		ctx.APIError(http.StatusUnprocessableEntity, "Remote visit required two factors authentication.")
	case repo_model.IsErrReachLimitOfRepo(err):
		span.Outcome("refused_repo_limit")
		utils.LogCurrentAPIAttrs(ctx, attribute.Int("migrate_owner_max_repos", repoOwner.MaxCreationLimit()), attribute.Int("migrate_owner_num_repos", repoOwner.NumRepos))
		ctx.APIError(http.StatusUnprocessableEntity, fmt.Sprintf("You have already reached your limit of %d repositories.", repoOwner.MaxCreationLimit()))
	case errors.As(err, &errNameReserved):
		span.Outcome("refused_name_not_allowed")
		ctx.APIError(http.StatusUnprocessableEntity, fmt.Sprintf("The username '%s' is reserved.", errNameReserved.Name))
	case errors.As(err, &errNameCharsNotAllowed):
		span.Outcome("refused_name_not_allowed")
		ctx.APIError(http.StatusUnprocessableEntity, fmt.Sprintf("The username '%s' contains invalid characters.", errNameCharsNotAllowed.Name))
	case errors.As(err, &errNamePatternNotAllowed):
		span.Outcome("refused_name_not_allowed")
		ctx.APIError(http.StatusUnprocessableEntity, fmt.Sprintf("The pattern '%s' is not allowed in a username.", errNamePatternNotAllowed.Pattern))
	case git.IsErrInvalidCloneAddr(err):
		span.Outcome("refused_remote_address")
		ctx.APIError(http.StatusUnprocessableEntity, err.Error())
	case base.IsErrNotSupported(err):
		span.Outcome("refused_not_supported")
		ctx.APIError(http.StatusUnprocessableEntity, err.Error())
	default:
		err = util.SanitizeErrorCredentialURLs(err)
		if migrations.IsAuthenticationError(err) {
			span.Outcome("refused_remote_auth")
			ctx.APIError(http.StatusUnprocessableEntity, fmt.Sprintf("Authentication failed: %v.", err))
		} else if _, ok := gitcmd.ErrorAsStderr(err); ok {
			span.Outcome("refused_remote_git_error")
			ctx.APIError(http.StatusUnprocessableEntity, fmt.Sprintf("Migration failed: %v.", err))
		} else {
			ctx.APIErrorInternal(err)
		}
	}
}

func handleRemoteAddrError(ctx *context.APIContext, err error) {
	if addrErr, ok := err.(*git.ErrInvalidCloneAddr); ok {
		utils.CurrentAPISpan(ctx).Outcome("refused_remote_address")
		utils.LogCurrentAPIAttrs(ctx, attribute.Bool("remote_address_url_error", addrErr.IsURLError),
			attribute.Bool("remote_address_permission_denied", addrErr.IsPermissionDenied), attribute.Bool("remote_address_invalid_path", addrErr.IsInvalidPath),
			attribute.Bool("remote_address_local_path", addrErr.LocalPath))
		switch {
		case addrErr.IsURLError:
			ctx.APIError(http.StatusUnprocessableEntity, "The provided URL is invalid.")
		case addrErr.IsPermissionDenied:
			if addrErr.LocalPath {
				ctx.APIError(http.StatusUnprocessableEntity, "You are not allowed to import local repositories.")
			} else {
				ctx.APIError(http.StatusUnprocessableEntity, "You can not import from disallowed hosts.")
			}
		case addrErr.IsInvalidPath:
			ctx.APIError(http.StatusUnprocessableEntity, "Invalid local path, it does not exist or not a directory.")
		default:
			ctx.APIErrorInternal(fmt.Errorf("unknown error type (ErrInvalidCloneAddr): %w", err))
		}
	} else {
		ctx.APIErrorInternal(err)
	}
}
