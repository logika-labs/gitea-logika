// Copyright 2020 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	audit_model "gitea.dev/models/audit"
	"gitea.dev/models/db"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unit"
	"gitea.dev/modules/git"
	"gitea.dev/modules/setting"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/util"
	"gitea.dev/modules/web"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/audit"
	"gitea.dev/services/context"
	"gitea.dev/services/convert"
	"gitea.dev/services/migrations"
	mirror_service "gitea.dev/services/mirror"

	"go.opentelemetry.io/otel/attribute"
)

// MirrorSync adds a mirrored repository to the sync queue
func MirrorSync(ctx *context.APIContext) {
	// swagger:operation POST /repos/{owner}/{repo}/mirror-sync repository repoMirrorSync
	// ---
	// summary: Sync a mirrored repository
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repo to sync
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repo to sync
	//   type: string
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/empty"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_repo_mirror_sync")
	defer span.End()

	repo := ctx.Repo.Repository
	span.LogAPIAttrs(attribute.Int("code_access_mode", int(ctx.Repo.Permission.UnitAccessMode(unit.TypeCode))),
		attribute.Bool("mirror_enabled", setting.Mirror.Enabled), attribute.Bool("repo_is_mirror", repo.IsMirror))

	if !ctx.Repo.Permission.CanWrite(unit.TypeCode) {
		ctx.APIError(http.StatusForbidden, "Must have write access")
	}

	if !setting.Mirror.Enabled {
		span.Outcome("refused_mirror_disabled")
		ctx.APIError(http.StatusBadRequest, "Mirror feature is disabled")
		return
	}

	_, err := repo_model.GetMirrorByRepoID(ctx, repo.ID)
	if err != nil && !errors.Is(err, repo_model.ErrMirrorNotExist) {
		ctx.APIErrorInternal(err)
		return
	}
	span.LogAPIAttrs(attribute.Bool("mirror_row_found", err == nil))
	if err != nil {
		span.Outcome("refused_not_mirror")
		ctx.APIError(http.StatusBadRequest, "Repository is not a mirror")
		return
	}

	mirror_service.AddPullMirrorToQueue(repo.ID)

	ctx.Status(http.StatusOK)
}

// PushMirrorSync adds all push mirrored repositories to the sync queue
func PushMirrorSync(ctx *context.APIContext) {
	// swagger:operation POST /repos/{owner}/{repo}/push_mirrors-sync repository repoPushMirrorSync
	// ---
	// summary: Sync all push mirrored repository
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repo to sync
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repo to sync
	//   type: string
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/empty"
	//   "400":
	//     "$ref": "#/responses/error"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "422":
	//     "$ref": "#/responses/validationError"
	span := utils.StartAPISpan(ctx, "api_repo_push_mirror_sync")
	defer span.End()

	span.LogAPIAttrs(attribute.Bool("mirror_enabled", setting.Mirror.Enabled), attribute.Int("repo_access_mode", int(ctx.Repo.Permission.AccessMode)))
	if !setting.Mirror.Enabled {
		span.Outcome("refused_mirror_disabled")
		ctx.APIError(http.StatusBadRequest, "Mirror feature is disabled")
		return
	}
	// Get All push mirrors of a specific repo
	pushMirrors, _, err := repo_model.GetPushMirrorsByRepoID(ctx, ctx.Repo.Repository.ID, db.ListOptions{})
	if err != nil {
		span.Fail(err)
		ctx.APIError(http.StatusNotFound, err.Error())
		return
	}

	failedPushMirrors := make([]string, 0)
	for _, mirror := range pushMirrors {
		ok := mirror_service.SyncPushMirror(ctx, mirror.ID)
		if !ok {
			failedPushMirrors = append(failedPushMirrors, mirror.RemoteName)
		}
	}
	span.LogAPIAttrs(attribute.Int("push_mirrors_found", len(pushMirrors)), attribute.Int("push_mirrors_failed", len(failedPushMirrors)))
	if len(failedPushMirrors) != 0 {
		span.Fail(fmt.Errorf("%d of %d push mirrors failed to sync", len(failedPushMirrors), len(pushMirrors)))
		ctx.APIError(http.StatusUnprocessableEntity, "error occurred when syncing push mirrors: "+strings.Join(failedPushMirrors, ", "))
		return
	}
	ctx.Status(http.StatusOK)
}

// ListPushMirrors get list of push mirrors of a repository
func ListPushMirrors(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/push_mirrors repository repoListPushMirrors
	// ---
	// summary: Get all push mirrors of the repository
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repo
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repo
	//   type: string
	//   required: true
	// - name: page
	//   in: query
	//   description: page number of results to return (1-based)
	//   type: integer
	// - name: limit
	//   in: query
	//   description: page size of results
	//   type: integer
	// responses:
	//   "200":
	//     "$ref": "#/responses/PushMirrorList"
	//   "400":
	//     "$ref": "#/responses/error"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_read", attribute.String("api_operation", "repo.ListPushMirrors"))
	defer span.End()

	if !setting.Mirror.Enabled {
		ctx.APIError(http.StatusBadRequest, "Mirror feature is disabled")
		return
	}

	repo := ctx.Repo.Repository
	// Get all push mirrors for the specified repository.
	pushMirrors, count, err := repo_model.GetPushMirrorsByRepoID(ctx, repo.ID, utils.GetListOptions(ctx))
	if err != nil {
		ctx.APIError(http.StatusNotFound, err.Error())
		return
	}

	responsePushMirrors := make([]*api.PushMirror, 0, len(pushMirrors))
	for _, mirror := range pushMirrors {
		m, err := convert.ToPushMirror(ctx, mirror)
		if err == nil {
			responsePushMirrors = append(responsePushMirrors, m)
		}
	}
	ctx.SetLinkHeader(int64(len(responsePushMirrors)), utils.GetListOptions(ctx).PageSize)
	ctx.SetTotalCountHeader(count)
	ctx.JSON(http.StatusOK, responsePushMirrors)
}

// GetPushMirrorByName get push mirror of a repository by name
func GetPushMirrorByName(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/push_mirrors/{name} repository repoGetPushMirrorByRemoteName
	// ---
	// summary: Get push mirror of the repository by remoteName
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repo
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repo
	//   type: string
	//   required: true
	// - name: name
	//   in: path
	//   description: remote name of push mirror
	//   type: string
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/PushMirror"
	//   "400":
	//     "$ref": "#/responses/error"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_read", attribute.String("api_operation", "repo.GetPushMirrorByName"))
	defer span.End()

	if !setting.Mirror.Enabled {
		ctx.APIError(http.StatusBadRequest, "Mirror feature is disabled")
		return
	}

	mirrorName := ctx.PathParam("name")
	// Get push mirror of a specific repo by remoteName
	pushMirror, exist, err := db.Get[repo_model.PushMirror](ctx, repo_model.PushMirrorOptions{
		RepoID:     ctx.Repo.Repository.ID,
		RemoteName: mirrorName,
	}.ToConds())
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	} else if !exist {
		ctx.APIErrorNotFound()
		return
	}

	m, err := convert.ToPushMirror(ctx, pushMirror)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	ctx.JSON(http.StatusOK, m)
}

// AddPushMirror adds a push mirror to a repository
func AddPushMirror(ctx *context.APIContext) {
	// swagger:operation POST /repos/{owner}/{repo}/push_mirrors repository repoAddPushMirror
	// ---
	// summary: add a push mirror to the repository
	// consumes:
	// - application/json
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repo
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repo
	//   type: string
	//   required: true
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/CreatePushMirrorOption"
	// responses:
	//   "200":
	//     "$ref": "#/responses/PushMirror"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "400":
	//     "$ref": "#/responses/error"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_repo_add_push_mirror")
	defer span.End()

	span.LogAPIAttrs(attribute.Bool("mirror_enabled", setting.Mirror.Enabled), attribute.Bool("mirror_new_push_disabled", setting.Mirror.DisableNewPush),
		attribute.Int("repo_access_mode", int(ctx.Repo.Permission.AccessMode)))
	if !setting.Mirror.Enabled {
		span.Outcome("refused_mirror_disabled")
		ctx.APIError(http.StatusBadRequest, "Mirror feature is disabled")
		return
	}

	if setting.Mirror.DisableNewPush {
		span.Outcome("refused_new_push_disabled")
		ctx.APIError(http.StatusForbidden, "the site administrator has disabled the creation of new push mirrors")
		return
	}

	pushMirror := web.GetForm[*api.CreatePushMirrorOption](ctx)
	CreatePushMirror(ctx, pushMirror)
}

// DeletePushMirrorByRemoteName deletes a push mirror from a repository by remoteName
func DeletePushMirrorByRemoteName(ctx *context.APIContext) {
	// swagger:operation DELETE /repos/{owner}/{repo}/push_mirrors/{name} repository repoDeletePushMirror
	// ---
	// summary: deletes a push mirror from a repository by remoteName
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repo
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repo
	//   type: string
	//   required: true
	// - name: name
	//   in: path
	//   description: remote name of the pushMirror
	//   type: string
	//   required: true
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "400":
	//     "$ref": "#/responses/error"
	span := utils.StartAPISpan(ctx, "api_repo_delete_push_mirror_by_remote_name")
	defer span.End()

	span.LogAPIAttrs(attribute.Bool("mirror_enabled", setting.Mirror.Enabled), attribute.Int("repo_access_mode", int(ctx.Repo.Permission.AccessMode)))
	if !setting.Mirror.Enabled {
		span.Outcome("refused_mirror_disabled")
		ctx.APIError(http.StatusBadRequest, "Mirror feature is disabled")
		return
	}

	remoteName := ctx.PathParam("name")
	byName := repo_model.PushMirrorOptions{RepoID: ctx.Repo.Repository.ID, RemoteName: remoteName}
	if found, err := db.Count[repo_model.PushMirror](ctx, byName); err == nil {
		span.LogAPIAttrs(attribute.Int64("push_mirrors_found", found))
	} else {
		span.Fail(err)
	}
	// Delete push mirror on repo by name.
	err := repo_model.DeletePushMirrors(ctx, byName)
	if err != nil {
		span.Fail(err)
		ctx.APIError(http.StatusNotFound, err.Error())
		return
	}
	if left, err := db.Count[repo_model.PushMirror](ctx, byName); err == nil {
		span.LogAPIAttrs(attribute.Int64("push_mirrors_left", left))
	} else {
		span.Fail(err)
	}
	_, remoteErr := git.GetRemoteAddress(ctx, ctx.Repo.Repository, remoteName)
	span.LogAPIAttrs(attribute.Bool("push_mirror_git_remote_left", remoteErr == nil))
	ctx.Status(http.StatusNoContent)
}

func CreatePushMirror(ctx *context.APIContext, mirrorOption *api.CreatePushMirrorOption) {
	repo := ctx.Repo.Repository
	span := utils.CurrentAPISpan(ctx)
	span.LogAPIAttrs(attribute.String("mirror_interval_requested", mirrorOption.Interval), attribute.Bool("sync_on_commit_requested", mirrorOption.SyncOnCommit),
		attribute.Int64("mirror_min_interval_seconds", int64(setting.Mirror.MinInterval.Seconds())),
		attribute.Bool("remote_credentials_given", mirrorOption.RemoteUsername != "" || mirrorOption.RemotePassword != ""))

	interval, err := time.ParseDuration(mirrorOption.Interval)
	if err != nil {
		span.Outcome("refused_mirror_interval_invalid")
		ctx.APIError(http.StatusBadRequest, fmt.Sprintf("invalid interval: %v", err))
		return
	}
	span.LogAPIAttrs(attribute.Int64("mirror_interval_requested_seconds", int64(interval.Seconds())))
	if interval != 0 && interval < setting.Mirror.MinInterval {
		span.Outcome("refused_mirror_interval_too_short")
		ctx.APIError(http.StatusBadRequest, fmt.Sprintf("interval is shorter than minimum %v", setting.Mirror.MinInterval.String()))
		return
	}

	address, err := git.ParseRemoteAddr(mirrorOption.RemoteAddress, mirrorOption.RemoteUsername, mirrorOption.RemotePassword)
	if err == nil {
		err = migrations.IsMigrateURLAllowed(address, ctx.Doer)
	}
	if err != nil {
		HandleRemoteAddressError(ctx, err)
		return
	}

	remoteSuffix := util.CryptoRandomString(10)

	remoteAddress, err := util.SanitizeURL(mirrorOption.RemoteAddress)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	pushMirror := &repo_model.PushMirror{
		RepoID:        repo.ID,
		Repo:          repo,
		RemoteName:    "remote_mirror_" + remoteSuffix,
		Interval:      interval,
		SyncOnCommit:  mirrorOption.SyncOnCommit,
		RemoteAddress: remoteAddress,
	}

	if err = db.Insert(ctx, pushMirror); err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	// if the registration of the push mirrorOption fails remove it from the database
	if err = mirror_service.AddPushMirrorRemote(ctx, pushMirror, address); err != nil {
		if err := repo_model.DeletePushMirrors(ctx, repo_model.PushMirrorOptions{ID: pushMirror.ID, RepoID: pushMirror.RepoID}); err != nil {
			ctx.APIErrorInternal(err)
			return
		}
		ctx.APIErrorInternal(err)
		return
	}
	audit.Record(ctx, audit_model.RepositoryMirrorPushAdd, repo, "mirror_id", pushMirror.ID, "remote_address", pushMirror.RemoteAddress)
	if stored, has, err := db.GetByID[repo_model.PushMirror](ctx, pushMirror.ID); err != nil || !has {
		span.Fail(util.Iif(err != nil, err, errors.New("created push mirror not found")))
	} else {
		storedURL, _ := url.Parse(stored.RemoteAddress)
		span.LogAPIAttrs(attribute.Int64("push_mirror_id", stored.ID), attribute.Int64("push_mirror_repo_id_after", stored.RepoID),
			attribute.Int64("mirror_interval_seconds", int64(stored.Interval.Seconds())), attribute.Bool("sync_on_commit", stored.SyncOnCommit),
			attribute.Bool("push_mirror_remote_has_credentials_after", storedURL != nil && storedURL.User != nil))
	}
	m, err := convert.ToPushMirror(ctx, pushMirror)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	ctx.JSON(http.StatusOK, m)
}

func HandleRemoteAddressError(ctx *context.APIContext, err error) {
	if addrErr, ok := err.(*git.ErrInvalidCloneAddr); ok {
		utils.CurrentAPISpan(ctx).Outcome("refused_remote_address")
		utils.LogCurrentAPIAttrs(ctx, attribute.Bool("remote_address_url_error", addrErr.IsURLError),
			attribute.Bool("remote_address_permission_denied", addrErr.IsPermissionDenied), attribute.Bool("remote_address_protocol_invalid", addrErr.IsProtocolInvalid))
		switch {
		case addrErr.IsProtocolInvalid:
			ctx.APIError(http.StatusBadRequest, "Invalid mirror protocol")
		case addrErr.IsURLError:
			ctx.APIError(http.StatusBadRequest, "Invalid Url ")
		case addrErr.IsPermissionDenied:
			ctx.APIError(http.StatusUnauthorized, "Permission denied")
		default:
			ctx.APIError(http.StatusBadRequest, "Unknown error")
		}
		return
	}
	utils.CurrentAPISpan(ctx).Fail(err) // no answer is written for this error
}
