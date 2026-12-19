// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package actions

// GitHub Actions Artifacts API Simple Description
//
// 1. Upload artifact
// 1.1. Post upload url
// Post: /api/actions_pipeline/_apis/pipelines/workflows/{run_id}/artifacts?api-version=6.0-preview
// Request:
// {
//  "Type": "actions_storage",
//  "Name": "artifact"
// }
// Response:
// {
// 	"fileContainerResourceUrl":"/api/actions_pipeline/_apis/pipelines/workflows/{run_id}/artifacts/{artifact_id}/upload"
// }
// it acquires an upload url for artifact upload
// 1.2. Upload artifact
// PUT: /api/actions_pipeline/_apis/pipelines/workflows/{run_id}/artifacts/{artifact_id}/upload?itemPath=artifact%2Ffilename
// it upload chunk with headers:
//    x-tfs-filelength: 1024 					// total file length
//    content-length: 1024 						// chunk length
//    x-actions-results-md5: md5sum 	// md5sum of chunk
//    content-range: bytes 0-1023/1024 // chunk range
// we save all chunks to one storage directory after md5sum check
// 1.3. Confirm upload
// PATCH: /api/actions_pipeline/_apis/pipelines/workflows/{run_id}/artifacts/{artifact_id}/upload?itemPath=artifact%2Ffilename
// it confirm upload and merge all chunks to one file, save this file to storage
//
// 2. Download artifact
// 2.1 list artifacts
// GET: /api/actions_pipeline/_apis/pipelines/workflows/{run_id}/artifacts?api-version=6.0-preview
// Response:
// {
// 	"count": 1,
// 	"value": [
// 		{
// 			"name": "artifact",
// 			"fileContainerResourceUrl": "/api/actions_pipeline/_apis/pipelines/workflows/{run_id}/artifacts/{artifact_id}/path"
// 		}
// 	]
// }
// 2.2 download artifact
// GET: /api/actions_pipeline/_apis/pipelines/workflows/{run_id}/artifacts/{artifact_id}/path?api-version=6.0-preview
// Response:
// {
//   "value": [
// 			{
// 	 			"contentLocation": "/api/actions_pipeline/_apis/pipelines/workflows/{run_id}/artifacts/{artifact_id}/download",
// 				"path": "artifact/filename",
// 				"itemType": "file"
// 			}
//   ]
// }
// 2.3 download artifact file
// GET: /api/actions_pipeline/_apis/pipelines/workflows/{run_id}/artifacts/{artifact_id}/download?itemPath=artifact%2Ffilename
// Response:
// download file
//

import (
	"crypto/md5"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"gitea.dev/models/actions"
	"gitea.dev/models/db"
	"gitea.dev/modules/httplib"
	"gitea.dev/modules/json"
	"gitea.dev/modules/log"
	"gitea.dev/modules/optional"
	"gitea.dev/modules/reqctx"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/storage"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"
	"gitea.dev/modules/web"
	web_types "gitea.dev/modules/web/types"
	actions_service "gitea.dev/services/actions"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
)

const artifactRouteBase = "/_apis/pipelines/workflows/{run_id}/artifacts"

type artifactContextKeyType struct{}

var artifactContextKey = artifactContextKeyType{}

type ArtifactContext struct {
	*context.Base

	ActionTask *actions.ActionTask

	op *artifactOp // the handler's unit of work, nil outside one
}

func init() {
	web.RegisterResponseStatusProvider[*ArtifactContext](func(req *http.Request) web_types.ResponseStatusProvider {
		return reqctx.MustContextValue[*ArtifactContext](req.Context(), artifactContextKey)
	})
}

func ArtifactsRoutes(prefix string) *web.Router {
	m := web.NewRouter()
	m.AfterRouting(ArtifactContexter())

	r := artifactRoutes{
		prefix: prefix,
		fs:     storage.ActionsArtifacts,
	}

	m.Group(artifactRouteBase, func() {
		// retrieve, list and confirm artifacts
		m.Combo("").Get(r.listArtifacts).Post(r.getUploadArtifactURL).Patch(r.confirmUploadArtifact)
		// handle container artifacts list and download
		m.Put("/{artifact_hash}/upload", r.uploadArtifact)
		// handle artifacts download
		m.Get("/{artifact_hash}/download_url", r.getDownloadArtifactURL)
		m.Get("/{artifact_id}/download", r.downloadArtifact)
	})

	// Job summary upload endpoint (GITHUB_STEP_SUMMARY).
	m.Put(jobSummaryRouteBase, uploadJobSummary)

	return m
}

func newArtifactContext(resp http.ResponseWriter, req *http.Request) *ArtifactContext {
	base := context.NewBaseContext(resp, req)
	ctx := &ArtifactContext{Base: base}
	ctx.SetContextValue(artifactContextKey, ctx)
	httplib.MarkRequestSupportPublicURL(ctx)
	return ctx
}

func ArtifactContexter() func(next http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(resp http.ResponseWriter, req *http.Request) {
			ctx := newArtifactContext(resp, req)
			op := ctx.startArtifactOp("artifact_auth")
			ended := false
			endAuth := func() {
				if !ended {
					ended = true
					op.end()
				}
			}
			defer endAuth()

			// action task call server api with Bearer ACTIONS_RUNTIME_TOKEN
			// we should verify the ACTIONS_RUNTIME_TOKEN
			authHeader := req.Header.Get("Authorization")
			if len(authHeader) == 0 || !strings.HasPrefix(authHeader, "Bearer ") {
				ctx.artifactOutcome("refused_bad_header")
				ctx.HTTPError(http.StatusUnauthorized, "Bad authorization header")
				return
			}

			// New runner uses jwt to authenticate
			tID, err := actions_service.ParseAuthorizationToken(req)

			var task *actions.ActionTask
			if err == nil {
				ctx.setArtifactAttrs(attribute.String("artifact_auth_kind", "jwt"))
				task, err = actions.GetTaskByID(req.Context(), tID)
				if err != nil {
					ctx.failArtifact(err)
					log.Error("Error runner api getting task by ID: %v", err)
					ctx.HTTPError(http.StatusInternalServerError, "Error runner api getting task by ID")
					return
				}
			} else {
				ctx.setArtifactAttrs(attribute.String("artifact_auth_kind", "task_token"))
				// Old runner uses GITEA_TOKEN to authenticate
				authToken := strings.TrimPrefix(authHeader, "Bearer ")

				task, err = actions.GetRunningTaskByToken(req.Context(), authToken)
				if err != nil {
					if errors.Is(err, util.ErrNotExist) {
						ctx.artifactOutcome("refused_unknown_token")
					} else {
						ctx.failArtifact(err)
					}
					log.Error("Error runner api getting task: %v", err)
					ctx.HTTPError(http.StatusInternalServerError, "Error runner api getting task")
					return
				}
			}
			ctx.setArtifactAttrs(attribute.Int64("task_id", task.ID), attribute.String("task_status", task.Status.String()))
			if task.Status != actions.StatusRunning {
				ctx.artifactOutcome("refused_task_not_running")
				log.Error("Error runner api getting task: task is not running")
				ctx.HTTPError(http.StatusInternalServerError, "Error runner api getting task: task is not running")
				return
			}

			if err := task.LoadJob(req.Context()); err != nil {
				ctx.failArtifact(err)
				log.Error("Error runner api getting job: %v", err)
				ctx.HTTPError(http.StatusInternalServerError, "Error runner api getting job")
				return
			}

			ctx.ActionTask = task
			ctx.setArtifactAttrs(attribute.Int64("task_run_id", task.Job.RunID), attribute.Int64("task_run_attempt_id", task.Job.RunAttemptID))
			ctx.artifactOutcome("granted")
			endAuth()
			next.ServeHTTP(ctx.Resp, ctx.Req)
		})
	}
}

type artifactRoutes struct {
	prefix string
	fs     storage.ObjectStorage
}

func (ar artifactRoutes) buildArtifactURL(ctx *ArtifactContext, runID int64, artifactHash, suffix string) string {
	uploadURL := strings.TrimSuffix(httplib.GuessCurrentAppURL(ctx), "/") + strings.TrimSuffix(ar.prefix, "/") +
		strings.ReplaceAll(artifactRouteBase, "{run_id}", strconv.FormatInt(runID, 10)) +
		"/" + artifactHash + "/" + suffix
	return uploadURL
}

type getUploadArtifactRequest struct {
	Type          string
	Name          string
	RetentionDays int64
}

type getUploadArtifactResponse struct {
	FileContainerResourceURL string `json:"fileContainerResourceUrl"`
}

// getUploadArtifactURL generates a URL for uploading an artifact
func (ar artifactRoutes) getUploadArtifactURL(ctx *ArtifactContext) {
	defer ctx.startArtifactOp("artifact_upload_prepare", attribute.String("artifact_api", "v3")).end()
	_, runID, ok := validateRunID(ctx)
	if !ok {
		return
	}

	var req getUploadArtifactRequest
	if err := json.NewDecoder(ctx.Req.Body).Decode(&req); err != nil {
		ctx.artifactOutcome("refused_invalid_body")
		log.Error("Error decode request body: %v", err)
		ctx.HTTPError(http.StatusInternalServerError, "Error decode request body")
		return
	}
	ctx.setArtifactAttrs(attribute.Int("artifact_name_length", len(req.Name)), attribute.Int64("artifact_retention_days", req.RetentionDays))

	// set retention days
	retentionQuery := ""
	if req.RetentionDays > 0 {
		retentionQuery = fmt.Sprintf("?retentionDays=%d", req.RetentionDays)
	}

	// use md5(artifact_name) to create upload url
	artifactHash := fmt.Sprintf("%x", md5.Sum([]byte(req.Name)))
	resp := getUploadArtifactResponse{
		FileContainerResourceURL: ar.buildArtifactURL(ctx, runID, artifactHash, "upload"+retentionQuery),
	}
	log.Debug("[artifact] get upload url: %s", resp.FileContainerResourceURL)
	ctx.artifactOutcome("done")
	ctx.JSON(http.StatusOK, resp)
}

func (ar artifactRoutes) uploadArtifact(ctx *ArtifactContext) {
	defer ctx.startArtifactOp("artifact_upload_chunk", attribute.String("artifact_api", "v3"), attribute.Int64("chunk_content_length", ctx.Req.ContentLength)).end()
	task, runID, ok := validateRunID(ctx)
	if !ok {
		return
	}
	artifactName, artifactPath, ok := parseArtifactItemPath(ctx)
	if !ok {
		return
	}

	fileRealTotalSize := getUploadFileSize(ctx)
	var expiry optional.Option[timeutil.TimeStamp]
	if days := ctx.FormOptionalInt64("retentionDays"); days.Has() {
		expiry = optional.Some(timeutil.TimeStampNow().Add(timeutil.Day * days.Value()))
	}
	artifact, err := actions.CreateArtifact(ctx, task, artifactName, artifactPath, expiry)
	if err != nil {
		ctx.failArtifact(err)
		log.Error("Error create or get artifact: %v", err)
		ctx.HTTPError(http.StatusInternalServerError, "Error create or get artifact")
		return
	}
	ctx.setArtifactAttrs(attribute.Int64("artifact_id", artifact.ID), attribute.Int64("artifact_run_id", artifact.RunID), attribute.Int64("artifact_file_size_declared", fileRealTotalSize))

	// save chunk to storage, if success, return chunks total size
	// if artifact is not gzip when uploading, chunksTotalSize ==  fileRealTotalSize
	// if artifact is gzip when uploading, chunksTotalSize <  fileRealTotalSize
	chunksTotalSize, err := saveUploadChunkV3GetTotalSize(ar.fs, ctx, artifact, runID)
	if err != nil {
		if ctx.op != nil && ctx.op.outcome == "" {
			ctx.failArtifact(err)
		}
		log.Error("Error save upload chunk: %v", err)
		ctx.HTTPError(http.StatusInternalServerError, "Error save upload chunk")
		return
	}

	// update artifact size if zero or not match, overwrite artifact size
	if artifact.FileSize == 0 ||
		artifact.FileCompressedSize == 0 ||
		artifact.FileSize != fileRealTotalSize ||
		artifact.FileCompressedSize != chunksTotalSize {
		artifact.FileSize = fileRealTotalSize
		artifact.FileCompressedSize = chunksTotalSize
		artifact.ContentEncodingOrType = util.Iif(ctx.Req.Header.Get("Content-Encoding") == actions.ContentEncodingV3Gzip, actions.ContentEncodingV3Gzip, "") // other values could be served as a v4 Content-Type
		if err := actions.UpdateArtifact(ctx, artifact, "file_size", "file_compressed_size", "content_encoding"); err != nil {
			ctx.failArtifact(err)
			log.Error("Error update artifact: %v", err)
			ctx.HTTPError(http.StatusInternalServerError, "Error update artifact")
			return
		}
		log.Debug("[artifact] update artifact size, artifact_id: %d, size: %d, compressed size: %d",
			artifact.ID, artifact.FileSize, artifact.FileCompressedSize)
	}

	ctx.setArtifactAttrs(attribute.Int64("artifact_file_size", artifact.FileSize), attribute.Int64("artifact_chunks_total_size", chunksTotalSize))
	ctx.artifactOutcome("done")
	ctx.JSON(http.StatusOK, map[string]string{
		"message": "success",
	})
}

// confirmUploadArtifact confirm upload artifact.
// if all chunks are uploaded, merge them to one file.
func (ar artifactRoutes) confirmUploadArtifact(ctx *ArtifactContext) {
	defer ctx.startArtifactOp("artifact_finalize", attribute.String("artifact_api", "v3")).end()
	_, runID, ok := validateRunID(ctx)
	if !ok {
		return
	}
	artifactName := ctx.Req.URL.Query().Get("artifactName")
	if artifactName == "" {
		ctx.artifactOutcome("refused_empty_name")
		log.Error("Error artifact name is empty")
		ctx.HTTPError(http.StatusBadRequest, "Error artifact name is empty")
		return
	}
	if err := mergeChunksForRun(ctx, ar.fs, runID, ctx.ActionTask.Job.RunAttemptID, artifactName); err != nil {
		ctx.failArtifact(err)
		log.Error("Error merge chunks: %v", err)
		ctx.HTTPError(http.StatusInternalServerError, "Error merge chunks")
		return
	}
	ctx.artifactOutcome("done")
	ctx.JSON(http.StatusOK, map[string]string{
		"message": "success",
	})
}

type (
	listArtifactsResponse struct {
		Count int64                       `json:"count"`
		Value []listArtifactsResponseItem `json:"value"`
	}
	listArtifactsResponseItem struct {
		Name                     string `json:"name"`
		FileContainerResourceURL string `json:"fileContainerResourceUrl"`
	}
)

func (ar artifactRoutes) listArtifacts(ctx *ArtifactContext) {
	defer ctx.startArtifactOp("artifact_list", attribute.String("artifact_api", "v3")).end()
	task, runID, ok := validateRunID(ctx)
	if !ok {
		return
	}
	attemptIDs, ok := readableArtifactAttemptIDs(ctx, task)
	if !ok {
		return
	}

	artifacts, err := actions.FindReadableArtifacts(ctx, actions.FindArtifactsOptions{
		RunID:         runID,
		RunAttemptIDs: attemptIDs,
		Status:        actions.ArtifactStatusUploadConfirmed,
	})
	if err != nil {
		ctx.failArtifact(err)
		log.Error("Error getting artifacts: %v", err)
		ctx.HTTPError(http.StatusInternalServerError, err.Error())
		return
	}
	ctx.setArtifactAttrs(listedArtifactAttrs(artifacts, runID, attemptIDs)...)
	if len(artifacts) == 0 {
		ctx.artifactOutcome("not_found")
		log.Debug("[artifact] handleListArtifacts, no artifacts")
		ctx.HTTPError(http.StatusNotFound)
		return
	}

	var (
		items  []listArtifactsResponseItem
		values = make(map[string]bool)
	)

	for _, art := range artifacts {
		if values[art.ArtifactName] {
			continue
		}
		artifactHash := fmt.Sprintf("%x", md5.Sum([]byte(art.ArtifactName)))
		item := listArtifactsResponseItem{
			Name:                     art.ArtifactName,
			FileContainerResourceURL: ar.buildArtifactURL(ctx, runID, artifactHash, "download_url"),
		}
		items = append(items, item)
		values[art.ArtifactName] = true

		log.Debug("[artifact] handleListArtifacts, name: %s, url: %s", item.Name, item.FileContainerResourceURL)
	}

	respData := listArtifactsResponse{
		Count: int64(len(items)),
		Value: items,
	}
	ctx.setArtifactAttrs(attribute.Int("artifacts_listed", len(items)))
	ctx.artifactOutcome("done")
	ctx.JSON(http.StatusOK, respData)
}

type (
	downloadArtifactResponse struct {
		Value []downloadArtifactResponseItem `json:"value"`
	}
	downloadArtifactResponseItem struct {
		Path            string `json:"path"`
		ItemType        string `json:"itemType"`
		ContentLocation string `json:"contentLocation"`
	}
)

// getDownloadArtifactURL generates download url for each artifact
func (ar artifactRoutes) getDownloadArtifactURL(ctx *ArtifactContext) {
	defer ctx.startArtifactOp("artifact_download", attribute.String("artifact_api", "v3"), attribute.String("artifact_download_step", "url")).end()
	task, runID, ok := validateRunID(ctx)
	if !ok {
		return
	}

	itemPath := util.PathJoinRel(ctx.Req.URL.Query().Get("itemPath"))
	if !validateArtifactHash(ctx, itemPath) {
		return
	}

	attemptIDs, ok := readableArtifactAttemptIDs(ctx, task)
	if !ok {
		return
	}

	artifacts, err := actions.FindReadableArtifacts(ctx, actions.FindArtifactsOptions{
		RunID:         runID,
		RunAttemptIDs: attemptIDs,
		ArtifactName:  itemPath,
		Status:        actions.ArtifactStatusUploadConfirmed,
	})
	if err != nil {
		ctx.failArtifact(err)
		log.Error("Error getting artifacts: %v", err)
		ctx.HTTPError(http.StatusInternalServerError, err.Error())
		return
	}
	ctx.setArtifactAttrs(listedArtifactAttrs(artifacts, runID, attemptIDs)...)
	ctx.setArtifactAttrs(attribute.String("artifact_name", itemPath))
	if len(artifacts) == 0 {
		ctx.artifactOutcome("not_found")
		log.Debug("[artifact] getDownloadArtifactURL, no artifacts")
		ctx.HTTPError(http.StatusNotFound)
		return
	}

	ctx.setArtifactAttrs(attribute.String("artifact_name_found", artifacts[0].ArtifactName))
	if itemPath != artifacts[0].ArtifactName {
		ctx.artifactOutcome("refused_name_mismatch")
		log.Error("Error mismatch artifact name, itemPath: %v, artifact: %v", itemPath, artifacts[0].ArtifactName)
		ctx.HTTPError(http.StatusBadRequest, "Error mismatch artifact name")
		return
	}

	var items []downloadArtifactResponseItem
	for _, artifact := range artifacts {
		var downloadURL string
		if setting.Actions.ArtifactStorage.ServeDirect() {
			u, err := ar.fs.ServeDirectURL(artifact.StoragePath, artifact.ArtifactName, ctx.Req.Method, nil)
			if err != nil && !errors.Is(err, storage.ErrURLNotSupported) {
				log.Error("Error getting serve direct url: %v", err)
			}
			if u != nil {
				downloadURL = u.String()
			}
		}
		if downloadURL == "" {
			downloadURL = ar.buildArtifactURL(ctx, runID, strconv.FormatInt(artifact.ID, 10), "download")
		}
		item := downloadArtifactResponseItem{
			Path:            util.PathJoinRel(itemPath, artifact.ArtifactPath),
			ItemType:        "file",
			ContentLocation: downloadURL,
		}
		log.Debug("[artifact] getDownloadArtifactURL, path: %s, url: %s", item.Path, item.ContentLocation)
		items = append(items, item)
	}
	respData := downloadArtifactResponse{
		Value: items,
	}
	ctx.artifactOutcome("done")
	ctx.JSON(http.StatusOK, respData)
}

// downloadArtifact downloads artifact content
func (ar artifactRoutes) downloadArtifact(ctx *ArtifactContext) {
	defer ctx.startArtifactOp("artifact_download", attribute.String("artifact_api", "v3"), attribute.String("artifact_download_step", "content")).end()
	task, runID, ok := validateRunID(ctx)
	if !ok {
		return
	}

	artifactID := ctx.PathParamInt64("artifact_id")
	artifact, exist, err := db.GetByID[actions.ActionArtifact](ctx, artifactID)
	if err != nil {
		ctx.failArtifact(err)
		log.Error("Error getting artifact: %v", err)
		ctx.HTTPError(http.StatusInternalServerError, err.Error())
		return
	}
	if !exist {
		ctx.artifactOutcome("not_found")
		log.Error("artifact with ID %d does not exist", artifactID)
		ctx.HTTPError(http.StatusNotFound, fmt.Sprintf("artifact with ID %d does not exist", artifactID))
		return
	}
	ctx.setArtifactAttrs(servedArtifactAttrs(artifact)...)
	if artifact.RunID != runID {
		ctx.artifactOutcome("refused_run_mismatch")
		log.Error("Error mismatch runID and artifactID, task: %v, artifact: %v", runID, artifactID)
		ctx.HTTPError(http.StatusBadRequest)
		return
	}
	// resolving the readable attempts costs a query, and an artifact of the task's own attempt never needs it
	if artifact.RunAttemptID != task.Job.RunAttemptID {
		attemptIDs, ok := readableArtifactAttemptIDs(ctx, task)
		if !ok {
			return
		}
		if !slices.Contains(attemptIDs, artifact.RunAttemptID) {
			ctx.artifactOutcome("refused_attempt_not_readable")
			log.Error("Error artifact %d belongs to run attempt %d, which the task cannot read: %v", artifactID, artifact.RunAttemptID, attemptIDs)
			ctx.HTTPError(http.StatusBadRequest)
			return
		}
	}
	if artifact.Status != actions.ArtifactStatusUploadConfirmed {
		ctx.artifactOutcome("not_found")
		log.Error("Error artifact not found: %s", artifact.Status.ToString())
		ctx.HTTPError(http.StatusNotFound, "Error artifact not found")
		return
	}

	fd, err := ar.fs.Open(artifact.StoragePath)
	if err != nil {
		ctx.failArtifact(err)
		log.Error("Error opening file: %v", err)
		ctx.HTTPError(http.StatusInternalServerError, err.Error())
		return
	}
	defer fd.Close()

	// if artifact is compressed, set content-encoding header to gzip
	if artifact.ContentEncodingOrType == actions.ContentEncodingV3Gzip {
		ctx.Resp.Header().Set("Content-Encoding", "gzip")
	}
	log.Debug("[artifact] downloadArtifact, name: %s, path: %s, storage: %s, size: %d", artifact.ArtifactName, artifact.ArtifactPath, artifact.StoragePath, artifact.FileSize)
	ctx.artifactOutcome("done")
	ctx.ServeContent(fd, context.ServeHeaderOptions{
		Filename:     artifact.ArtifactName,
		LastModified: artifact.CreatedUnix.AsLocalTime(),
	})
}

// servedArtifactAttrs are the values a download decides on: whose run and attempt the artifact is and its state.
func servedArtifactAttrs(artifact *actions.ActionArtifact) []attribute.KeyValue {
	return []attribute.KeyValue{
		attribute.Int64("artifact_id", artifact.ID),
		attribute.Int64("artifact_run_id", artifact.RunID),
		attribute.Int64("artifact_run_attempt_id", artifact.RunAttemptID),
		attribute.Int("artifact_status_code", int(artifact.Status)),
	}
}

// listedArtifactAttrs counts what a lookup found, and how much of it lies outside the run and attempts the task may read.
func listedArtifactAttrs(artifacts []*actions.ActionArtifact, runID int64, attemptIDs []int64) []attribute.KeyValue {
	outside := 0
	for _, a := range artifacts {
		if a.RunID != runID || !slices.Contains(attemptIDs, a.RunAttemptID) {
			outside++
		}
	}
	return []attribute.KeyValue{
		attribute.Int("artifacts_found", len(artifacts)),
		attribute.Int("artifacts_found_outside_scope", outside),
	}
}
