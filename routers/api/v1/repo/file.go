// Copyright 2014 The Gogs Authors. All rights reserved.
// Copyright 2018 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	git_model "gitea.dev/models/git"
	"gitea.dev/models/unit"
	"gitea.dev/modules/git"
	"gitea.dev/modules/httpcache"
	"gitea.dev/modules/httplib"
	"gitea.dev/modules/json"
	"gitea.dev/modules/lfs"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/storage"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/util"
	"gitea.dev/modules/web"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/routers/common"
	"gitea.dev/services/context"
	pull_service "gitea.dev/services/pull"
	files_service "gitea.dev/services/repository/files"

	"go.opentelemetry.io/otel/attribute"
)

const giteaObjectTypeHeader = "X-Gitea-Object-Type"

// GetRawFile get a file by path on a repository
func GetRawFile(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/raw/{filepath} repository repoGetRawFile
	// ---
	// summary: Get a file from a repository
	// produces:
	// - application/octet-stream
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
	// - name: filepath
	//   in: path
	//   description: path of the file to get, it should be "{ref}/{filepath}". If there is no ref could be inferred, it will be treated as the default branch
	//   type: string
	//   required: true
	// - name: ref
	//   in: query
	//   description: "The name of the commit/branch/tag. Default to the repository’s default branch"
	//   type: string
	//   required: false
	// responses:
	//   200:
	//     description: Returns raw file content.
	//     schema:
	//       type: file
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_repo_contents_read", attribute.String("api_operation", "repo.GetRawFile"), attribute.Bool("repo_is_empty", ctx.Repo.Repository.IsEmpty))
	defer span.End()

	if ctx.Repo.Repository.IsEmpty {
		ctx.APIErrorNotFound()
		return
	}

	blob, entry, lastModified := getBlobForEntry(ctx)
	if ctx.Written() {
		return
	}

	ctx.RespHeader().Set(giteaObjectTypeHeader, string(files_service.GetObjectTypeFromTreeEntry(entry)))

	if err := common.ServeBlob(ctx.Base, ctx.Repo.Repository, ctx.Repo.TreePath, blob, lastModified); err != nil {
		ctx.APIErrorInternal(err)
	}
}

// GetRawFileOrLFS get a file by repo's path, redirecting to LFS if necessary.
func GetRawFileOrLFS(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/media/{filepath} repository repoGetRawFileOrLFS
	// ---
	// summary: Get a file or it's LFS object from a repository
	// produces:
	// - application/octet-stream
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
	// - name: filepath
	//   in: path
	//   description: path of the file to get, it should be "{ref}/{filepath}". If there is no ref could be inferred, it will be treated as the default branch
	//   type: string
	//   required: true
	// - name: ref
	//   in: query
	//   description: "The name of the commit/branch/tag. Default to the repository’s default branch"
	//   type: string
	//   required: false
	// responses:
	//   200:
	//     description: Returns raw file content.
	//     schema:
	//       type: file
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_repo_contents_read", attribute.String("api_operation", "repo.GetRawFileOrLFS"), attribute.Bool("repo_is_empty", ctx.Repo.Repository.IsEmpty))
	defer span.End()

	if ctx.Repo.Repository.IsEmpty {
		ctx.APIErrorNotFound()
		return
	}

	blob, entry, lastModified := getBlobForEntry(ctx)
	if ctx.Written() {
		return
	}

	ctx.RespHeader().Set(giteaObjectTypeHeader, string(files_service.GetObjectTypeFromTreeEntry(entry)))

	// LFS Pointer files are at most 1024 bytes - so any blob greater than 1024 bytes cannot be an LFS file
	if blob.Size(ctx) > lfs.MetaFileMaxSize {
		// First handle caching for the blob
		if httpcache.HandleGenericETagPrivateCache(ctx.Req, ctx.Resp, `"`+blob.ID.String()+`"`, lastModified) {
			return
		}

		// If not cached - serve!
		if err := common.ServeBlob(ctx.Base, ctx.Repo.Repository, ctx.Repo.TreePath, blob, lastModified); err != nil {
			ctx.APIErrorInternal(err)
		}
		return
	}

	// OK, now the blob is known to have at most 1024 (lfs pointer max size) bytes,
	// we can simply read this in one go (This saves reading it twice)
	lfsPointerBuf, err := blob.GetBlobBytes(ctx, lfs.MetaFileMaxSize)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	// Check if the blob represents a pointer
	pointer, _ := lfs.ReadPointerFromBuffer(lfsPointerBuf)

	// if it's not a pointer, just serve the data directly
	if !pointer.IsValid() {
		httplib.ServeUserContentByReader(ctx.Req, ctx.Resp, int64(len(lfsPointerBuf)), bytes.NewReader(lfsPointerBuf), httplib.ServeHeaderOptions{Filename: blob.Name()})
		return
	}

	// Now check if there is a MetaObject for this pointer
	meta, err := git_model.GetLFSMetaObjectByOid(ctx, ctx.Repo.Repository.ID, pointer.Oid)

	// If there isn't one, just serve the data directly
	if errors.Is(err, git_model.ErrLFSObjectNotExist) {
		httplib.ServeUserContentByReader(ctx.Req, ctx.Resp, int64(len(lfsPointerBuf)), bytes.NewReader(lfsPointerBuf), httplib.ServeHeaderOptions{Filename: blob.Name()})
		return
	} else if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	// Handle caching for the LFS object OID
	if httpcache.HandleGenericETagPrivateCache(ctx.Req, ctx.Resp, `"`+pointer.Oid+`"`, meta.UpdatedUnix.AsTimePtr()) {
		return
	}

	if setting.LFS.Storage.ServeDirect() {
		// If we have a signed url (S3, object storage), redirect to this directly.
		u, err := storage.LFS.ServeDirectURL(pointer.RelativePath(), blob.Name(), ctx.Req.Method, nil)
		if u != nil && err == nil {
			ctx.Redirect(u.String())
			return
		}
	}

	lfsDataFile, err := lfs.ReadMetaObject(meta.Pointer)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	defer lfsDataFile.Close()
	httplib.ServeUserContentByFile(ctx.Base.Req, ctx.Base.Resp, lfsDataFile, httplib.ServeHeaderOptions{Filename: blob.Name()})
}

func getBlobForEntry(ctx *context.APIContext) (blob *git.Blob, entry *git.TreeEntry, lastModified *time.Time) {
	utils.LogCurrentAPIAttrs(ctx, attribute.String("ref_commit_sha", ctx.Repo.Commit.ID.String()))
	entry, err := ctx.Repo.Commit.GetTreeEntryByPath(ctx, ctx.Repo.GitRepo, ctx.Repo.TreePath)
	if err != nil {
		if git.IsErrNotExist(err) {
			utils.LogCurrentAPIAttrs(ctx, attribute.String("contents_entry_kind", "missing"))
			ctx.APIErrorNotFound()
		} else {
			ctx.APIErrorInternal(err)
		}
		return nil, nil, nil
	}
	utils.LogCurrentAPIAttrs(ctx, attribute.String("contents_entry_kind", string(files_service.GetObjectTypeFromTreeEntry(entry))))

	if entry.IsDir() || entry.IsSubModule() {
		ctx.APIErrorNotFound()
		return nil, nil, nil
	}

	latestCommit, err := ctx.Repo.GitRepo.GetTreePathLatestCommit(ctx, ctx.Repo.Commit.ID.String(), ctx.Repo.TreePath)
	if err != nil {
		ctx.APIErrorInternal(err)
		return nil, nil, nil
	}
	when := &latestCommit.Committer.When

	return entry.Blob(ctx.Repo.GitRepo), entry, when
}

// GetArchive get archive of a repository
func GetArchive(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/archive/{archive} repository repoGetArchive
	// ---
	// summary: Get an archive of a repository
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
	// - name: archive
	//   in: path
	//   description: the git reference for download with attached archive format (e.g. master.zip)
	//   type: string
	//   required: true
	// - name: path
	//   in: query
	//   type: array
	//   items:
	//     type: string
	//   description: subpath of the repository to download
	//   collectionFormat: multi
	// responses:
	//   200:
	//     description: success
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_repo_archive_download", attribute.String("api_operation", "repo.GetArchive"))
	defer span.End()

	serveRepoArchive(ctx, ctx.PathParam("*"), ctx.FormStrings("path"))
}

// GetEditorconfig get editor config of a repository
func GetEditorconfig(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/editorconfig/{filepath} repository repoGetEditorConfig
	// ---
	// summary: Get the EditorConfig definitions of a file in a repository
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
	// - name: filepath
	//   in: path
	//   description: filepath of file to get
	//   type: string
	//   required: true
	// - name: ref
	//   in: query
	//   description: "The name of the commit/branch/tag. Default to the repository’s default branch."
	//   type: string
	//   required: false
	// responses:
	//   200:
	//     description: success
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_read", attribute.String("api_operation", "repo.GetEditorconfig"))
	defer span.End()

	ec, _, err := ctx.Repo.GetEditorconfig(ctx)
	if err != nil {
		ctx.APIErrorAuto(err)
		return
	}

	fileName := ctx.PathParam("filename")
	def, err := ec.GetDefinitionForFilename(fileName)
	if err != nil {
		ctx.APIErrorNotFound(err.Error())
		return
	}
	ctx.JSON(http.StatusOK, def)
}

func base64Reader(s string) (io.ReadSeeker, error) {
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, err
	}
	return bytes.NewReader(b), nil
}

func ReqChangeRepoFileOptionsAndCheck(ctx *context.APIContext) {
	commonOpts := web.GetForm[api.FileOptionsInterface](ctx).GetFileOptions()
	commonOpts.BranchName = util.IfZero(commonOpts.BranchName, ctx.Repo.Repository.DefaultBranch)
	commonOpts.NewBranchName = util.IfZero(commonOpts.NewBranchName, commonOpts.BranchName)
	canWrite := ctx.Repo.CanWriteToBranch(ctx, ctx.Doer, commonOpts.NewBranchName)
	outcome := "allowed"
	if !canWrite && !ctx.IsUserSiteAdmin() {
		outcome = "refused_branch_not_writable"
	}
	utils.LogAPIDecision(ctx, "api_branch_write_check", outcome,
		attribute.Int64("repo_id", ctx.Repo.Repository.ID),
		attribute.Int("unit_access_mode", int(ctx.Repo.Permission.UnitAccessMode(unit.TypeCode))),
		attribute.Bool("actor_is_admin", ctx.IsUserSiteAdmin()),
		attribute.Bool("branch_writable", canWrite),
		attribute.Bool("new_branch_requested", commonOpts.NewBranchName != commonOpts.BranchName),
	)
	if outcome != "allowed" {
		ctx.APIError(http.StatusForbidden, "user should have a permission to write to the target branch")
	}
}

func logFilesChanged(ctx *context.APIContext, opts *files_service.ChangeRepoFilesOptions, resp *api.FilesResponse) {
	utils.LogCurrentAPIAttrs(ctx, attribute.Int("files_requested", len(opts.Files)))
	if resp == nil {
		return
	}
	sha := ""
	if resp.Commit != nil {
		sha = resp.Commit.SHA
	}
	utils.LogCurrentAPIAttrs(ctx,
		attribute.String("commit_sha_created", sha),
		attribute.Int("files_in_response", len(resp.Files)),
	)
	if sha != "" {
		logFilesAfter(ctx, opts.Files, sha)
	}
}

// logFileSHABefore logs the blob SHA the request names beside the one at the path on the branch before the change, empty when absent.
func logFileSHABefore(ctx *context.APIContext, branch, treePath, requested string) {
	utils.LogCurrentAPIAttrs(ctx, attribute.String("file_sha_requested", requested))
	if ctx.Repo.GitRepo == nil {
		return // an empty repository has no file to compare with
	}
	commit, err := ctx.Repo.GitRepo.GetBranchCommit(ctx, cmp.Or(branch, ctx.Repo.Repository.DefaultBranch))
	if err != nil {
		return // the files service refuses an unknown branch
	}
	before := ""
	if entry, err := commit.GetTreeEntryByPath(ctx, ctx.Repo.GitRepo, treePath); err == nil {
		before = entry.ID.String()
	}
	utils.LogCurrentAPIAttrs(ctx, attribute.String("file_sha_before", before))
}

// logFilesAfter reads each changed path back from the commit the change created.
func logFilesAfter(ctx *context.APIContext, files []*files_service.ChangeRepoFile, commitSHA string) {
	gitRepo, err := git.RepositoryFromRequestContextOrOpen(ctx, ctx.Repo.Repository) // an empty repository has none open yet
	if err != nil {
		utils.CurrentAPISpan(ctx).Fail(err)
		return
	}
	commit, err := gitRepo.GetCommit(ctx, commitSHA)
	if err != nil {
		utils.CurrentAPISpan(ctx).Fail(err)
		return
	}
	entryAt := func(path string) (*git.TreeEntry, bool) {
		entry, err := commit.GetTreeEntryByPath(ctx, gitRepo, path)
		if err != nil && !git.IsErrNotExist(err) {
			utils.CurrentAPISpan(ctx).Fail(err)
		}
		return entry, err == nil
	}
	var missing, left, sizeMismatch int
	for _, f := range files {
		entry, exists := entryAt(f.TreePath)
		if f.Operation == "delete" {
			if exists {
				left++
			}
			continue
		}
		if !exists {
			missing++
			continue
		}
		if f.FromTreePath != "" && f.FromTreePath != f.TreePath {
			if _, fromExists := entryAt(f.FromTreePath); fromExists {
				left++
			}
		}
		r, ok := f.ContentReader.(*bytes.Reader)
		if !ok || entry.Blob(gitRepo).Size(ctx) == r.Size() {
			continue
		}
		if buf, err := entry.Blob(gitRepo).GetBlobBytes(ctx, lfs.MetaFileMaxSize); err == nil {
			if p, _ := lfs.ReadPointerFromBuffer(buf); p.IsValid() && p.Size == r.Size() {
				continue
			}
		}
		sizeMismatch++
	}
	utils.LogCurrentAPIAttrs(ctx, attribute.Int("files_missing_after", missing), attribute.Int("files_left_after", left),
		attribute.Int("files_size_mismatch_after", sizeMismatch))
}

// getAPIChangeRepoFileOptions requires ReqChangeRepoFileOptionsAndCheck to have run, it fills in the branch defaults
func getAPIChangeRepoFileOptions[T api.FileOptionsInterface](ctx *context.APIContext) (apiOpts T, opts *files_service.ChangeRepoFilesOptions) {
	apiOpts = web.GetForm[T](ctx)
	commonOpts := apiOpts.GetFileOptions()
	opts = &files_service.ChangeRepoFilesOptions{
		Message:   commonOpts.Message,
		OldBranch: commonOpts.BranchName,
		NewBranch: commonOpts.NewBranchName,
		ForcePush: commonOpts.ForcePush,
		Committer: &files_service.IdentityOptions{
			GitUserName:  commonOpts.Committer.Name,
			GitUserEmail: commonOpts.Committer.Email,
		},
		Author: &files_service.IdentityOptions{
			GitUserName:  commonOpts.Author.Name,
			GitUserEmail: commonOpts.Author.Email,
		},
		Dates: &files_service.CommitDateOptions{
			Author:    commonOpts.Dates.Author,
			Committer: commonOpts.Dates.Committer,
		},
		Signoff: commonOpts.Signoff,
	}
	if opts.Dates.Author.IsZero() {
		opts.Dates.Author = time.Now()
	}
	if opts.Dates.Committer.IsZero() {
		opts.Dates.Committer = time.Now()
	}
	return apiOpts, opts
}

// ChangeFiles handles API call for modifying multiple files
func ChangeFiles(ctx *context.APIContext) {
	// swagger:operation POST /repos/{owner}/{repo}/contents repository repoChangeFiles
	// ---
	// summary: Modify multiple files in a repository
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
	//   required: true
	//   schema:
	//     "$ref": "#/definitions/ChangeFilesOptions"
	// responses:
	//   "201":
	//     "$ref": "#/responses/FilesResponse"
	//   "403":
	//     "$ref": "#/responses/error"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "422":
	//     "$ref": "#/responses/error"
	//   "423":
	//     "$ref": "#/responses/repoArchivedError"
	span := utils.StartAPISpan(ctx, "api_repo_change_files")
	defer span.End()

	apiOpts, opts := getAPIChangeRepoFileOptions[*api.ChangeFilesOptions](ctx)
	if ctx.Written() {
		return
	}
	for _, file := range apiOpts.Files {
		contentReader, err := base64Reader(file.ContentBase64)
		if err != nil {
			ctx.APIError(http.StatusUnprocessableEntity, err.Error())
			return
		}
		// FIXME: ChangeFileOperation.SHA is NOT required for update or delete if last commit is provided in the options
		// But the LastCommitID is not provided in the API options, need to fully fix them in API
		changeRepoFile := &files_service.ChangeRepoFile{
			Operation:     file.Operation,
			TreePath:      file.Path,
			FromTreePath:  file.FromPath,
			ContentReader: contentReader,
			SHA:           file.SHA,
		}
		opts.Files = append(opts.Files, changeRepoFile)
	}

	if opts.Message == "" {
		opts.Message = changeFilesCommitMessage(ctx, opts.Files)
	}

	if filesResponse, err := files_service.ChangeRepoFiles(ctx, ctx.Repo.Repository, ctx.Doer, opts); err != nil {
		logFilesChanged(ctx, opts, nil)
		handleChangeRepoFilesError(ctx, err)
	} else {
		logFilesChanged(ctx, opts, filesResponse)
		ctx.JSON(http.StatusCreated, filesResponse)
	}
}

// CreateFile handles API call for creating a file
func CreateFile(ctx *context.APIContext) {
	// swagger:operation POST /repos/{owner}/{repo}/contents/{filepath} repository repoCreateFile
	// ---
	// summary: Create a file in a repository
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
	// - name: filepath
	//   in: path
	//   description: path of the file to create
	//   type: string
	//   required: true
	// - name: body
	//   in: body
	//   required: true
	//   schema:
	//     "$ref": "#/definitions/CreateFileOptions"
	// responses:
	//   "201":
	//     "$ref": "#/responses/FileResponse"
	//   "403":
	//     "$ref": "#/responses/error"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "422":
	//     "$ref": "#/responses/error"
	//   "423":
	//     "$ref": "#/responses/repoArchivedError"
	span := utils.StartAPISpan(ctx, "api_repo_create_file")
	defer span.End()

	apiOpts, opts := getAPIChangeRepoFileOptions[*api.CreateFileOptions](ctx)
	if ctx.Written() {
		return
	}
	contentReader, err := base64Reader(apiOpts.ContentBase64)
	if err != nil {
		ctx.APIError(http.StatusUnprocessableEntity, err.Error())
		return
	}

	opts.Files = append(opts.Files, &files_service.ChangeRepoFile{
		Operation:     "create",
		TreePath:      ctx.PathParam("*"),
		ContentReader: contentReader,
	})
	if opts.Message == "" {
		opts.Message = changeFilesCommitMessage(ctx, opts.Files)
	}

	if filesResponse, err := files_service.ChangeRepoFiles(ctx, ctx.Repo.Repository, ctx.Doer, opts); err != nil {
		logFilesChanged(ctx, opts, nil)
		handleChangeRepoFilesError(ctx, err)
	} else {
		logFilesChanged(ctx, opts, filesResponse)
		fileResponse := files_service.GetFileResponseFromFilesResponse(filesResponse, 0)
		ctx.JSON(http.StatusCreated, fileResponse)
	}
}

// UpdateFile handles API call for updating a file
func UpdateFile(ctx *context.APIContext) {
	// swagger:operation PUT /repos/{owner}/{repo}/contents/{filepath} repository repoUpdateFile
	// ---
	// summary: Update a file in a repository if SHA is set, or create the file if SHA is not set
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
	// - name: filepath
	//   in: path
	//   description: path of the file to update
	//   type: string
	//   required: true
	// - name: body
	//   in: body
	//   required: true
	//   schema:
	//     "$ref": "#/definitions/UpdateFileOptions"
	// responses:
	//   "200":
	//     "$ref": "#/responses/FileResponse"
	//   "201":
	//     "$ref": "#/responses/FileResponse"
	//   "403":
	//     "$ref": "#/responses/error"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "422":
	//     "$ref": "#/responses/error"
	//   "423":
	//     "$ref": "#/responses/repoArchivedError"
	span := utils.StartAPISpan(ctx, "api_repo_update_file")
	defer span.End()

	apiOpts, opts := getAPIChangeRepoFileOptions[*api.UpdateFileOptions](ctx)
	if ctx.Written() {
		return
	}
	contentReader, err := base64Reader(apiOpts.ContentBase64)
	if err != nil {
		ctx.APIError(http.StatusUnprocessableEntity, err.Error())
		return
	}
	willCreate := apiOpts.SHA == ""
	logFileSHABefore(ctx, opts.OldBranch, cmp.Or(apiOpts.FromPath, ctx.PathParam("*")), apiOpts.SHA)
	opts.Files = append(opts.Files, &files_service.ChangeRepoFile{
		Operation:     util.Iif(willCreate, "create", "update"),
		ContentReader: contentReader,
		SHA:           apiOpts.SHA,
		FromTreePath:  apiOpts.FromPath,
		TreePath:      ctx.PathParam("*"),
	})
	if opts.Message == "" {
		opts.Message = changeFilesCommitMessage(ctx, opts.Files)
	}

	if filesResponse, err := files_service.ChangeRepoFiles(ctx, ctx.Repo.Repository, ctx.Doer, opts); err != nil {
		logFilesChanged(ctx, opts, nil)
		handleChangeRepoFilesError(ctx, err)
	} else {
		logFilesChanged(ctx, opts, filesResponse)
		fileResponse := files_service.GetFileResponseFromFilesResponse(filesResponse, 0)
		ctx.JSON(util.Iif(willCreate, http.StatusCreated, http.StatusOK), fileResponse)
	}
}

func handleChangeRepoFilesError(ctx *context.APIContext, err error) {
	utils.LogCurrentAPIAttrs(ctx, attribute.String("file_change_error_type", fmt.Sprintf("%T", err)))
	if errPushRejected, ok := err.(*git.ErrPushRejected); ok {
		ctx.APIError(http.StatusForbidden, errPushRejected.Message)
		return
	}
	if files_service.IsErrUserCannotCommit(err) || pull_service.IsErrFilePathProtected(err) {
		ctx.APIError(http.StatusForbidden, err.Error())
		return
	}
	if git_model.IsErrBranchAlreadyExists(err) || files_service.IsErrFilenameInvalid(err) || pull_service.IsErrSHADoesNotMatch(err) ||
		files_service.IsErrFilePathInvalid(err) || files_service.IsErrRepoFileAlreadyExists(err) ||
		files_service.IsErrCommitIDDoesNotMatch(err) || files_service.IsErrSHAOrCommitIDNotProvided(err) {
		ctx.APIError(http.StatusUnprocessableEntity, err.Error())
		return
	}
	if errors.Is(err, util.ErrNotExist) {
		ctx.APIError(http.StatusNotFound, err.Error())
		return
	}
	ctx.APIErrorInternal(err)
}

// format commit message if empty
func changeFilesCommitMessage(ctx *context.APIContext, files []*files_service.ChangeRepoFile) string {
	var (
		createFiles []string
		updateFiles []string
		deleteFiles []string
	)
	for _, file := range files {
		switch file.Operation {
		case "create":
			createFiles = append(createFiles, file.TreePath)
		case "update", "upload", "rename": // upload and rename works like "update", there is no translation for them at the moment
			updateFiles = append(updateFiles, file.TreePath)
		case "delete":
			deleteFiles = append(deleteFiles, file.TreePath)
		}
	}
	message := ""
	if len(createFiles) != 0 {
		message += ctx.Locale.TrString("repo.editor.add", strings.Join(createFiles, ", ")+"\n")
	}
	if len(updateFiles) != 0 {
		message += ctx.Locale.TrString("repo.editor.update", strings.Join(updateFiles, ", ")+"\n")
	}
	if len(deleteFiles) != 0 {
		message += ctx.Locale.TrString("repo.editor.delete", strings.Join(deleteFiles, ", "))
	}
	return strings.Trim(message, "\n")
}

// DeleteFile Delete a file in a repository
func DeleteFile(ctx *context.APIContext) {
	// swagger:operation DELETE /repos/{owner}/{repo}/contents/{filepath} repository repoDeleteFile
	// ---
	// summary: Delete a file in a repository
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
	// - name: filepath
	//   in: path
	//   description: path of the file to delete
	//   type: string
	//   required: true
	// - name: body
	//   in: body
	//   required: true
	//   schema:
	//     "$ref": "#/definitions/DeleteFileOptions"
	// responses:
	//   "200":
	//     "$ref": "#/responses/FileDeleteResponse"
	//   "400":
	//     "$ref": "#/responses/error"
	//   "403":
	//     "$ref": "#/responses/error"
	//   "404":
	//     "$ref": "#/responses/error"
	//   "422":
	//     "$ref": "#/responses/error"
	//   "423":
	//     "$ref": "#/responses/repoArchivedError"
	span := utils.StartAPISpan(ctx, "api_repo_delete_file")
	defer span.End()

	apiOpts, opts := getAPIChangeRepoFileOptions[*api.DeleteFileOptions](ctx)
	if ctx.Written() {
		return
	}

	logFileSHABefore(ctx, opts.OldBranch, ctx.PathParam("*"), apiOpts.SHA)
	opts.Files = append(opts.Files, &files_service.ChangeRepoFile{
		Operation: "delete",
		SHA:       apiOpts.SHA,
		TreePath:  ctx.PathParam("*"),
	})
	if opts.Message == "" {
		opts.Message = changeFilesCommitMessage(ctx, opts.Files)
	}

	if filesResponse, err := files_service.ChangeRepoFiles(ctx, ctx.Repo.Repository, ctx.Doer, opts); err != nil {
		logFilesChanged(ctx, opts, nil)
		handleChangeRepoFilesError(ctx, err)
	} else {
		logFilesChanged(ctx, opts, filesResponse)
		fileResponse := files_service.GetFileResponseFromFilesResponse(filesResponse, 0)
		ctx.JSON(http.StatusOK, fileResponse) // FIXME on APIv2: return http.StatusNoContent
	}
}

func resolveRefCommit(ctx *context.APIContext, ref string, minCommitIDLen ...int) *utils.RefCommit {
	ref = util.IfZero(ref, ctx.Repo.Repository.DefaultBranch)
	refCommit, err := utils.ResolveRefCommit(ctx, ctx.Repo.Repository, ref, minCommitIDLen...)
	if err != nil {
		ctx.APIErrorAuto(err)
	}
	return refCommit
}

func GetContentsExt(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/contents-ext/{filepath} repository repoGetContentsExt
	// ---
	// summary: The extended "contents" API, to get file metadata and/or content, or list a directory.
	// description: It guarantees that only one of the response fields is set if the request succeeds.
	//              Users can pass "includes=file_content" or "includes=lfs_metadata" to retrieve more fields.
	//              "includes=file_content" only works for single file, if you need to retrieve file contents in batch,
	//              use "file-contents" API after listing the directory.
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
	// - name: filepath
	//   in: path
	//   description: path of the dir, file, symlink or submodule in the repo. Swagger requires path parameter to be "required",
	//                you can leave it empty or pass a single dot (".") to get the root directory.
	//   type: string
	//   required: true
	// - name: ref
	//   in: query
	//   description: the name of the commit/branch/tag, default to the repository’s default branch.
	//   type: string
	//   required: false
	// - name: includes
	//   in: query
	//   description: By default this API's response only contains file's metadata. Use comma-separated "includes" options to retrieve more fields.
	//                Option "file_content" will try to retrieve the file content, "lfs_metadata" will try to retrieve LFS metadata,
	//                "commit_metadata" will try to retrieve commit metadata, and "commit_message" will try to retrieve commit message.
	//   type: string
	//   required: false
	// responses:
	//   "200":
	//     "$ref": "#/responses/ContentsExtResponse"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_repo_contents_read", attribute.String("api_operation", "repo.GetContentsExt"))
	defer span.End()

	if treePath := ctx.PathParam("*"); treePath == "." || treePath == "/" {
		ctx.SetPathParam("*", "") // workaround for swagger, it requires path parameter to be "required", but we need to list root directory
	}
	opts := files_service.GetContentsOrListOptions{TreePath: ctx.PathParam("*")}
	for includeOpt := range strings.SplitSeq(ctx.FormString("includes"), ",") {
		if includeOpt == "" {
			continue
		}
		switch includeOpt {
		case "file_content":
			opts.IncludeSingleFileContent = true
		case "lfs_metadata":
			opts.IncludeLfsMetadata = true
		case "commit_metadata":
			opts.IncludeCommitMetadata = true
		case "commit_message":
			opts.IncludeCommitMessage = true
		default:
			ctx.APIError(http.StatusBadRequest, fmt.Sprintf("unknown include option %q", includeOpt))
			return
		}
	}
	ctx.JSON(http.StatusOK, getRepoContents(ctx, opts))
}

func GetContents(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/contents/{filepath} repository repoGetContents
	// ---
	// summary: Gets the metadata and contents (if a file) of an entry in a repository, or a list of entries if a dir.
	// description: This API follows GitHub's design, and it is not easy to use. Recommend users to use the "contents-ext" API instead.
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
	// - name: filepath
	//   in: path
	//   description: path of the dir, file, symlink or submodule in the repo
	//   type: string
	//   required: true
	// - name: ref
	//   in: query
	//   description: "The name of the commit/branch/tag. Default to the repository’s default branch."
	//   type: string
	//   required: false
	// responses:
	//   "200":
	//     "$ref": "#/responses/ContentsResponse"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_repo_contents_read", attribute.String("api_operation", "repo.GetContents"))
	defer span.End()

	ret := getRepoContents(ctx, files_service.GetContentsOrListOptions{
		TreePath:                 ctx.PathParam("*"),
		IncludeSingleFileContent: true,
		IncludeCommitMetadata:    true,
	})
	if ctx.Written() {
		return
	}
	ctx.JSON(http.StatusOK, util.Iif[any](ret.FileContents != nil, ret.FileContents, ret.DirContents))
}

func getRepoContents(ctx *context.APIContext, opts files_service.GetContentsOrListOptions) *api.ContentsExtResponse {
	refCommit := resolveContentsRef(ctx)
	if ctx.Written() {
		return nil
	}
	ret, err := files_service.GetContentsOrList(ctx, ctx.Repo.Repository, ctx.Repo.GitRepo, refCommit, opts)
	if err != nil {
		ctx.APIErrorAuto(err)
		return nil
	}
	return &ret
}

// resolveContentsRef resolves the ref a contents read asks for, logging it beside the commit it resolved to and the default branch's.
func resolveContentsRef(ctx *context.APIContext) *utils.RefCommit {
	ref := ctx.FormTrim("ref")
	utils.LogCurrentAPIAttrs(ctx, attribute.Int64("ref_input_length", int64(len(ref))))
	if ref == "" {
		if sha, err := git.GetBranchCommitID(ctx, ctx.Repo.Repository, ctx.Repo.Repository.DefaultBranch); err == nil {
			utils.LogCurrentAPIAttrs(ctx, attribute.String("default_branch_sha", sha))
		}
	}
	refCommit := resolveRefCommit(ctx, ref)
	if refCommit != nil {
		utils.LogCurrentAPIAttrs(ctx, attribute.String("ref_commit_sha", refCommit.CommitID))
	}
	return refCommit
}

func GetContentsList(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/contents repository repoGetContentsList
	// ---
	// summary: Gets the metadata of all the entries of the root dir.
	// description: This API follows GitHub's design, and it is not easy to use. Recommend users to use our "contents-ext" API instead.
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
	// - name: ref
	//   in: query
	//   description: "The name of the commit/branch/tag. Default to the repository’s default branch."
	//   type: string
	//   required: false
	// responses:
	//   "200":
	//     "$ref": "#/responses/ContentsListResponse"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_read", attribute.String("api_operation", "repo.GetContentsList"))
	defer span.End()

	// same as GetContents(), this function is here because swagger fails if path is empty in GetContents() interface
	GetContents(ctx)
}

func GetFileContentsGet(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/file-contents repository repoGetFileContents
	// ---
	// summary: Get the metadata and contents of requested files
	// description: See the POST method. This GET method supports using JSON encoded request body in query parameter.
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
	// - name: ref
	//   in: query
	//   description: "The name of the commit/branch/tag. Default to the repository’s default branch."
	//   type: string
	//   required: false
	// - name: body
	//   in: query
	//   description: "The JSON encoded body (see the POST request): {\"files\": [\"filename1\", \"filename2\"]}"
	//   type: string
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/ContentsListResponse"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_repo_contents_read", attribute.String("api_operation", "repo.GetFileContentsGet"))
	defer span.End()

	// The POST method requires "write" permission, so we also support this "GET" method
	opts := &api.GetFilesOptions{}
	if err := json.Unmarshal(util.UnsafeStringToBytes(ctx.FormString("body")), opts); err != nil {
		ctx.APIError(http.StatusBadRequest, "invalid body parameter")
		return
	}
	handleGetFileContents(ctx, opts)
}

func GetFileContentsPost(ctx *context.APIContext) {
	// swagger:operation POST /repos/{owner}/{repo}/file-contents repository repoGetFileContentsPost
	// ---
	// summary: Get the metadata and contents of requested files
	// description: Uses automatic pagination based on default page size and
	// 							max response size and returns the maximum allowed number of files.
	//							Files which could not be retrieved are null. Files which are too large
	//							are being returned with `encoding == null`, `content == null` and `size > 0`,
	//							they can be requested separately by using the `download_url`.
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
	// - name: ref
	//   in: query
	//   description: "The name of the commit/branch/tag. Default to the repository’s default branch."
	//   type: string
	//   required: false
	// - name: body
	//   in: body
	//   required: true
	//   schema:
	//     "$ref": "#/definitions/GetFilesOptions"
	// responses:
	//   "200":
	//     "$ref": "#/responses/ContentsListResponse"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_repo_contents_read", attribute.String("api_operation", "repo.GetFileContentsPost"))
	defer span.End()

	// This is actually a "read" request, but we need to accept a "files" list, then POST method seems easy to use.
	// But the permission system requires that the caller must have "write" permission to use POST method.
	// At the moment, there is no other way to get around the permission check, so there is a "GET" workaround method above.
	handleGetFileContents(ctx, web.GetForm[*api.GetFilesOptions](ctx))
}

func handleGetFileContents(ctx *context.APIContext, opts *api.GetFilesOptions) {
	utils.LogCurrentAPIAttrs(ctx, attribute.Int("contents_paths_requested", len(opts.Files)))
	refCommit := resolveContentsRef(ctx)
	if ctx.Written() {
		return
	}
	filesResponse := files_service.GetContentsListFromTreePaths(ctx, ctx.Repo.Repository, ctx.Repo.GitRepo, refCommit, opts.Files)
	var respBytes int
	for _, f := range filesResponse {
		if f != nil && f.Content != nil {
			respBytes += len(*f.Content)
		}
	}
	utils.LogCurrentAPIAttrs(ctx, attribute.Int("contents_paths_in_response", len(filesResponse)), attribute.Int("contents_response_bytes", respBytes),
		attribute.Int("list_default_page_size", setting.API.DefaultPagingNum), attribute.Int64("contents_max_response_bytes", setting.API.DefaultMaxResponseSize))
	ctx.JSON(http.StatusOK, util.SliceNilAsEmpty(filesResponse))
}
