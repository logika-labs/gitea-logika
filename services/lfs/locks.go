// Copyright 2017 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package lfs

import (
	"net/http"
	"strconv"
	"strings"

	auth_model "gitea.dev/models/auth"
	git_model "gitea.dev/models/git"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/modules/json"
	lfs_module "gitea.dev/modules/lfs"
	"gitea.dev/modules/log"
	"gitea.dev/modules/setting"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/util"
	"gitea.dev/services/context"
	"gitea.dev/services/convert"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// handleLockListOut answers with the found lock and returns how many locks it listed and the outcome
func handleLockListOut(ctx *context.Context, span trace.Span, repo *repo_model.Repository, lock *git_model.LFSLock, err error) (int64, string) {
	if err != nil {
		if git_model.IsErrLFSLockNotExist(err) {
			ctx.JSON(http.StatusOK, api.LFSLockList{
				Locks: []*api.LFSLock{},
			})
			return 0, "listed"
		}
		ctx.JSON(http.StatusInternalServerError, api.LFSLockError{
			Message: "unable to list locks : Internal Server Error",
		})
		return 0, "failed"
	}
	span.SetAttributes(attribute.Int64("lfs_lock_repo_id", lock.RepoID))
	if repo.ID != lock.RepoID {
		ctx.JSON(http.StatusOK, api.LFSLockList{
			Locks: []*api.LFSLock{},
		})
		return 0, "listed"
	}
	ctx.JSON(http.StatusOK, api.LFSLockList{
		Locks: []*api.LFSLock{convert.ToLFSLock(ctx, lock)},
	})
	return 1, "listed"
}

func lockRepoRefusal(err error) (string, error) {
	if repo_model.IsErrRepoNotExist(err) {
		return "refused_repo_not_found", nil
	}
	return "failed", err
}

func countLocksOfOtherRepos(locks []*git_model.LFSLock, repoID int64) (n int64) {
	for _, l := range locks {
		if l.RepoID != repoID {
			n++
		}
	}
	return n
}

func clampLockLimit(limit int) int {
	if limit > setting.LFS.LocksPagingNum && setting.LFS.LocksPagingNum > 0 {
		return setting.LFS.LocksPagingNum
	} else if limit < 0 {
		return 0
	}
	return limit
}

// GetListLockHandler list locks
func GetListLockHandler(ctx *context.Context) {
	rv := getRequestContext(ctx)

	_, span := tracer.Start(ctx, "lfs_lock_list")
	outcome := "failed"
	var spanErr error
	var returned, otherRepo int64
	defer func() {
		span.SetAttributes(attribute.Int64("actor_id", doerID(ctx)), attribute.Int64("lfs_locks_returned", returned), attribute.Int64("lfs_locks_other_repo", otherRepo))
		endLFSSpan(span, outcome, spanErr)
	}()

	repository, err := repo_model.GetRepositoryByOwnerAndName(ctx, rv.User, rv.Repo)
	if err != nil {
		outcome, spanErr = lockRepoRefusal(err)
		log.Debug("Could not find repository: %s/%s - %s", rv.User, rv.Repo, err)
		ctx.Resp.Header().Set("WWW-Authenticate", `Basic realm="gitea-lfs"`)
		ctx.JSON(http.StatusUnauthorized, api.LFSLockError{
			Message: "You must have pull access to list locks",
		})
		return
	}
	repository.MustOwner(ctx)
	span.SetAttributes(attribute.Int64("repo_id", repository.ID))

	context.CheckRepoScopedToken(ctx, repository, auth_model.Read)
	if ctx.Written() {
		outcome = "refused_token_scope"
		return
	}

	authenticated := authenticate(ctx, repository, rv.Authorization, true, false)
	if !authenticated {
		outcome = "refused_unauthorized"
		ctx.Resp.Header().Set("WWW-Authenticate", `Basic realm="gitea-lfs"`)
		ctx.JSON(http.StatusUnauthorized, api.LFSLockError{
			Message: "You must have pull access to list locks",
		})
		return
	}
	ctx.Resp.Header().Set("Content-Type", lfs_module.MediaType)

	cursor := max(ctx.FormInt("cursor"), 0)
	limit := clampLockLimit(ctx.FormInt("limit"))
	span.SetAttributes(
		attribute.Int64("lfs_lock_limit_requested", int64(ctx.FormInt("limit"))),
		attribute.Int64("lfs_lock_limit", int64(limit)),
		attribute.Int64("lfs_locks_paging_num", int64(setting.LFS.LocksPagingNum)),
	)
	id := ctx.FormString("id")
	if id != "" { // Case where we request a specific id
		v, err := strconv.ParseInt(id, 10, 64)
		if err != nil {
			outcome = "refused_bad_request"
			ctx.JSON(http.StatusBadRequest, api.LFSLockError{
				Message: "bad request : " + err.Error(),
			})
			return
		}
		lock, err := git_model.GetLFSLockByIDAndRepo(ctx, v, repository.ID)
		if err != nil && !git_model.IsErrLFSLockNotExist(err) {
			spanErr = err
			log.Error("Unable to get lock with ID[%s]: Error: %v", v, err)
		}
		returned, outcome = handleLockListOut(ctx, span, repository, lock, err)
		return
	}

	path := ctx.FormString("path")
	if path != "" { // Case where we request a specific id
		lock, err := git_model.GetLFSLock(ctx, repository, path)
		if err != nil && !git_model.IsErrLFSLockNotExist(err) {
			spanErr = err
			log.Error("Unable to get lock for repository %-v with path %s: Error: %v", repository, path, err)
		}
		returned, outcome = handleLockListOut(ctx, span, repository, lock, err)
		return
	}

	// If no query params path or id
	lockList, err := git_model.GetLFSLockByRepoID(ctx, repository.ID, cursor, limit)
	if err != nil {
		spanErr = err
		log.Error("Unable to list locks for repository ID[%d]: Error: %v", repository.ID, err)
		ctx.JSON(http.StatusInternalServerError, api.LFSLockError{
			Message: "unable to list locks : Internal Server Error",
		})
		return
	}
	lockListAPI := make([]*api.LFSLock, len(lockList))
	next := ""
	otherRepo = countLocksOfOtherRepos(lockList, repository.ID)
	for i, l := range lockList {
		lockListAPI[i] = convert.ToLFSLock(ctx, l)
	}
	if limit > 0 && len(lockList) == limit {
		next = strconv.Itoa(cursor + 1)
	}
	returned, outcome = int64(len(lockListAPI)), "listed"
	ctx.JSON(http.StatusOK, api.LFSLockList{
		Locks: lockListAPI,
		Next:  next,
	})
}

// PostLockHandler create lock
func PostLockHandler(ctx *context.Context) {
	userName := ctx.PathParam("username")
	repoName := strings.TrimSuffix(ctx.PathParam("reponame"), ".git")
	authorization := ctx.Req.Header.Get("Authorization")

	_, span := tracer.Start(ctx, "lfs_lock_create")
	outcome := "failed"
	var spanErr error
	defer func() {
		span.SetAttributes(attribute.Int64("actor_id", doerID(ctx)))
		endLFSSpan(span, outcome, spanErr)
	}()

	repository, err := repo_model.GetRepositoryByOwnerAndName(ctx, userName, repoName)
	if err != nil {
		outcome, spanErr = lockRepoRefusal(err)
		log.Error("Unable to get repository: %s/%s Error: %v", userName, repoName, err)
		ctx.Resp.Header().Set("WWW-Authenticate", `Basic realm="gitea-lfs"`)
		ctx.JSON(http.StatusUnauthorized, api.LFSLockError{
			Message: "You must have push access to create locks",
		})
		return
	}
	repository.MustOwner(ctx)
	span.SetAttributes(attribute.Int64("repo_id", repository.ID))

	context.CheckRepoScopedToken(ctx, repository, auth_model.Write)
	if ctx.Written() {
		outcome = "refused_token_scope"
		return
	}

	authenticated := authenticate(ctx, repository, authorization, true, true)
	if !authenticated {
		outcome = "refused_unauthorized"
		ctx.Resp.Header().Set("WWW-Authenticate", `Basic realm="gitea-lfs"`)
		ctx.JSON(http.StatusUnauthorized, api.LFSLockError{
			Message: "You must have push access to create locks",
		})
		return
	}

	ctx.Resp.Header().Set("Content-Type", lfs_module.MediaType)

	var req api.LFSLockRequest
	bodyReader := ctx.Req.Body
	defer bodyReader.Close()

	dec := json.NewDecoder(bodyReader)
	if err := dec.Decode(&req); err != nil {
		outcome = "refused_bad_request"
		log.Warn("Failed to decode lock request as json. Error: %v", err)
		writeStatus(ctx, http.StatusBadRequest)
		return
	}

	span.SetAttributes(attribute.String("lfs_lock_path", util.PathJoinRel(req.Path)))
	lock, err := git_model.CreateLFSLock(ctx, repository, &git_model.LFSLock{
		Path:    req.Path,
		OwnerID: ctx.Doer.ID,
	})
	if err != nil {
		if git_model.IsErrLFSLockAlreadyExist(err) {
			outcome = "refused_exists"
			if lock != nil {
				span.SetAttributes(attribute.Int64("lfs_lock_owner_id", lock.OwnerID), attribute.Int64("lfs_lock_repo_id", lock.RepoID), attribute.String("lfs_lock_stored_path", lock.Path))
			}
			ctx.JSON(http.StatusConflict, api.LFSLockError{
				Lock:    convert.ToLFSLock(ctx, lock),
				Message: "already created lock",
			})
			return
		}
		spanErr = err
		log.Error("Unable to CreateLFSLock in repository %-v at %s for user %-v: Error: %v", repository, req.Path, ctx.Doer, err)
		ctx.JSON(http.StatusInternalServerError, api.LFSLockError{
			Message: "internal server error : Internal Server Error",
		})
		return
	}
	outcome = "created"
	span.SetAttributes(attribute.Int64("lfs_lock_id", lock.ID), attribute.Int64("lfs_lock_owner_id", lock.OwnerID), attribute.Int64("lfs_lock_repo_id", lock.RepoID), attribute.String("lfs_lock_stored_path", lock.Path))
	ctx.JSON(http.StatusCreated, api.LFSLockResponse{Lock: convert.ToLFSLock(ctx, lock)})
}

// VerifyLockHandler list locks for verification
func VerifyLockHandler(ctx *context.Context) {
	userName := ctx.PathParam("username")
	repoName := strings.TrimSuffix(ctx.PathParam("reponame"), ".git")
	authorization := ctx.Req.Header.Get("Authorization")

	_, span := tracer.Start(ctx, "lfs_lock_verify")
	outcome := "failed"
	var spanErr error
	defer func() {
		span.SetAttributes(attribute.Int64("actor_id", doerID(ctx)))
		endLFSSpan(span, outcome, spanErr)
	}()

	repository, err := repo_model.GetRepositoryByOwnerAndName(ctx, userName, repoName)
	if err != nil {
		outcome, spanErr = lockRepoRefusal(err)
		log.Error("Unable to get repository: %s/%s Error: %v", userName, repoName, err)
		ctx.Resp.Header().Set("WWW-Authenticate", `Basic realm="gitea-lfs"`)
		ctx.JSON(http.StatusUnauthorized, api.LFSLockError{
			Message: "You must have push access to verify locks",
		})
		return
	}
	repository.MustOwner(ctx)
	span.SetAttributes(attribute.Int64("repo_id", repository.ID))

	context.CheckRepoScopedToken(ctx, repository, auth_model.Read)
	if ctx.Written() {
		outcome = "refused_token_scope"
		return
	}

	authenticated := authenticate(ctx, repository, authorization, true, true)
	if !authenticated {
		outcome = "refused_unauthorized"
		ctx.Resp.Header().Set("WWW-Authenticate", `Basic realm="gitea-lfs"`)
		ctx.JSON(http.StatusUnauthorized, api.LFSLockError{
			Message: "You must have push access to verify locks",
		})
		return
	}

	ctx.Resp.Header().Set("Content-Type", lfs_module.MediaType)

	cursor := max(ctx.FormInt("cursor"), 0)
	limit := clampLockLimit(ctx.FormInt("limit"))
	span.SetAttributes(
		attribute.Int64("lfs_lock_limit_requested", int64(ctx.FormInt("limit"))),
		attribute.Int64("lfs_lock_limit", int64(limit)),
		attribute.Int64("lfs_locks_paging_num", int64(setting.LFS.LocksPagingNum)),
	)
	lockList, err := git_model.GetLFSLockByRepoID(ctx, repository.ID, cursor, limit)
	if err != nil {
		spanErr = err
		log.Error("Unable to list locks for repository ID[%d]: Error: %v", repository.ID, err)
		ctx.JSON(http.StatusInternalServerError, api.LFSLockError{
			Message: "unable to list locks : Internal Server Error",
		})
		return
	}
	next := ""
	if limit > 0 && len(lockList) == limit {
		next = strconv.Itoa(cursor + 1)
	}
	lockOursListAPI := make([]*api.LFSLock, 0, len(lockList))
	lockTheirsListAPI := make([]*api.LFSLock, 0, len(lockList))
	for _, l := range lockList {
		if l.OwnerID == ctx.Doer.ID {
			lockOursListAPI = append(lockOursListAPI, convert.ToLFSLock(ctx, l))
		} else {
			lockTheirsListAPI = append(lockTheirsListAPI, convert.ToLFSLock(ctx, l))
		}
	}
	outcome = "listed"
	span.SetAttributes(
		attribute.Int64("lfs_locks_other_repo", countLocksOfOtherRepos(lockList, repository.ID)),
		attribute.Int64("lfs_locks_returned", int64(len(lockList))),
		attribute.Int64("lfs_locks_ours", int64(len(lockOursListAPI))),
		attribute.Int64("lfs_locks_theirs", int64(len(lockTheirsListAPI))),
	)
	ctx.JSON(http.StatusOK, api.LFSLockListVerify{
		Ours:   lockOursListAPI,
		Theirs: lockTheirsListAPI,
		Next:   next,
	})
}

// UnLockHandler delete locks
func UnLockHandler(ctx *context.Context) {
	userName := ctx.PathParam("username")
	repoName := strings.TrimSuffix(ctx.PathParam("reponame"), ".git")
	authorization := ctx.Req.Header.Get("Authorization")

	_, span := tracer.Start(ctx, "lfs_lock_delete")
	outcome := "failed"
	var spanErr error
	defer func() {
		span.SetAttributes(attribute.Int64("actor_id", doerID(ctx)))
		endLFSSpan(span, outcome, spanErr)
	}()

	repository, err := repo_model.GetRepositoryByOwnerAndName(ctx, userName, repoName)
	if err != nil {
		outcome, spanErr = lockRepoRefusal(err)
		log.Error("Unable to get repository: %s/%s Error: %v", userName, repoName, err)
		ctx.Resp.Header().Set("WWW-Authenticate", `Basic realm="gitea-lfs"`)
		ctx.JSON(http.StatusUnauthorized, api.LFSLockError{
			Message: "You must have push access to delete locks",
		})
		return
	}
	repository.MustOwner(ctx)
	span.SetAttributes(attribute.Int64("repo_id", repository.ID))

	context.CheckRepoScopedToken(ctx, repository, auth_model.Write)
	if ctx.Written() {
		outcome = "refused_token_scope"
		return
	}

	authenticated := authenticate(ctx, repository, authorization, true, true)
	if !authenticated {
		outcome = "refused_unauthorized"
		ctx.Resp.Header().Set("WWW-Authenticate", `Basic realm="gitea-lfs"`)
		ctx.JSON(http.StatusUnauthorized, api.LFSLockError{
			Message: "You must have push access to delete locks",
		})
		return
	}

	ctx.Resp.Header().Set("Content-Type", lfs_module.MediaType)

	var req api.LFSLockDeleteRequest
	bodyReader := ctx.Req.Body
	defer bodyReader.Close()

	dec := json.NewDecoder(bodyReader)
	if err := dec.Decode(&req); err != nil {
		outcome = "refused_bad_request"
		log.Warn("Failed to decode lock request as json. Error: %v", err)
		writeStatus(ctx, http.StatusBadRequest)
		return
	}

	span.SetAttributes(attribute.Int64("lfs_lock_id", ctx.PathParamInt64("lid")), attribute.Bool("lfs_lock_force", req.Force))
	lock, err := git_model.DeleteLFSLockByID(ctx, ctx.PathParamInt64("lid"), repository, ctx.Doer, req.Force)
	if err != nil {
		spanErr = err
		log.Error("Unable to DeleteLFSLockByID[%d] by user %-v with force %t: Error: %v", ctx.PathParamInt64("lid"), ctx.Doer, req.Force, err)
		ctx.JSON(http.StatusInternalServerError, api.LFSLockError{
			Message: "unable to delete lock : Internal Server Error",
		})
		return
	}
	outcome = "deleted"
	span.SetAttributes(attribute.Int64("lfs_lock_owner_id", lock.OwnerID), attribute.Int64("lfs_lock_repo_id", lock.RepoID), attribute.String("lfs_lock_stored_path", lock.Path))
	ctx.JSON(http.StatusOK, api.LFSLockResponse{Lock: convert.ToLFSLock(ctx, lock)})
}
