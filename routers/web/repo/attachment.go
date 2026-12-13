// Copyright 2017 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"net/http"

	auth_model "gitea.dev/models/auth"
	access_model "gitea.dev/models/perm/access"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unit"
	"gitea.dev/modules/httpcache"
	"gitea.dev/modules/httplib"
	"gitea.dev/modules/log"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/storage"
	"gitea.dev/services/attachment"
	"gitea.dev/services/context"
	"gitea.dev/services/context/upload"
	repo_service "gitea.dev/services/repository"

	"go.opentelemetry.io/otel/attribute"
)

func attachmentReadScope(unitType unit.Type) (auth_model.AccessTokenScope, bool) {
	switch unitType {
	case unit.TypeIssues, unit.TypePullRequests:
		return auth_model.AccessTokenScopeReadIssue, true
	case unit.TypeReleases:
		return auth_model.AccessTokenScopeReadRepository, true
	default:
		return "", false
	}
}

// UploadIssueAttachment response for Issue/PR attachments
func UploadIssueAttachment(ctx *context.Context) {
	uploadAttachment(ctx, ctx.Repo.Repository.ID, attachment.UploadAttachmentForIssue)
}

// UploadReleaseAttachment response for uploading release attachments
func UploadReleaseAttachment(ctx *context.Context) {
	uploadAttachment(ctx, ctx.Repo.Repository.ID, attachment.UploadAttachmentForRelease)
}

// UploadAttachment response for uploading attachments
func uploadAttachment(ctx *context.Context, repoID int64, uploadFunc attachment.UploadAttachmentFunc) {
	if !setting.Attachment.Enabled {
		ctx.HTTPError(http.StatusNotFound, "attachment is not enabled")
		return
	}

	file, header, err := ctx.Req.FormFile("file")
	if err != nil {
		ctx.ServerError("FormFile", err)
		return
	}
	defer file.Close()

	uploaderFile := attachment.NewLimitedUploaderKnownSize(file, header.Size)
	attach, err := uploadFunc(ctx, uploaderFile, &repo_model.Attachment{
		Name:       header.Filename,
		UploaderID: ctx.Doer.ID,
		RepoID:     repoID,
	})
	if err != nil {
		if upload.IsErrFileTypeForbidden(err) {
			ctx.HTTPError(http.StatusBadRequest, err.Error())
			return
		}
		ctx.ServerError("uploadAttachment(uploadFunc)", err)
		return
	}

	log.Trace("New attachment uploaded: %s", attach.UUID)
	ctx.JSON(http.StatusOK, map[string]string{
		"uuid": attach.UUID,
	})
}

func DeletePendingAttachment(ctx *context.Context) {
	file := ctx.FormString("file")
	attach, err := repo_model.GetAttachmentByUUID(ctx, file)
	if err != nil {
		ctx.ServerError("GetAttachmentByUUID", err)
		return
	}

	// only uploader can delete their own pending (unlinked) attachment,
	// linked attachments are managed by the linked entity (issue, release, etc.) and cannot be deleted directly
	canDelete := attach.RepoID == ctx.Repo.Repository.ID &&
		attach.UploaderID == ctx.Doer.ID &&
		!attach.IsLinked()
	if !canDelete {
		ctx.HTTPError(http.StatusForbidden)
		return
	}

	err = repo_model.DeleteAttachment(ctx, attach, true)
	if err != nil {
		ctx.ServerError("DeleteAttachment", err)
		return
	}
	ctx.JSON(http.StatusOK, map[string]string{
		"uuid": attach.UUID,
	})
}

// ServeAttachment serve attachments with the given UUID
func ServeAttachment(ctx *context.Context, uuid string) {
	u := BeginUnit(ctx, "attachment_serve", attribute.Bool("doer_is_signed", ctx.IsSigned))
	defer u.End()
	if ctx.IsSigned {
		u.Set(attribute.Int64("user_id", DoerID(ctx)))
	}
	attach, err := repo_model.GetAttachmentByUUID(ctx, uuid)
	if err != nil {
		if repo_model.IsErrAttachmentNotExist(err) {
			u.Outcome("refused_not_found")
			ctx.HTTPError(http.StatusNotFound)
		} else {
			u.Fail(err)
			ctx.ServerError("GetAttachmentByUUID", err)
		}
		return
	}

	unitType, repoID, err := repo_service.GetAttachmentLinkedTypeAndRepoID(ctx, attach)
	u.Set(attribute.Int64("attachment_id", attach.ID),
		attribute.Int64("attachment_uploader_user_id", attach.UploaderID),
		attribute.Int64("attachment_release_id", attach.ReleaseID),
		attribute.Int64("attachment_linked_unit_type", int64(unitType)),
		attribute.Bool("attachment_is_linked", unitType != unit.TypeInvalid))
	if err != nil {
		u.Fail(err)
		ctx.ServerError("GetAttachmentLinkedTypeAndRepoID", err)
		return
	}
	if repoID == 0 {
		repoID = attach.RepoID
	}
	u.Set(attribute.Int64("attachment_repo_id", repoID))
	if ctx.Repo.Repository != nil {
		u.Set(attribute.Int64("repo_id", RepoID(ctx)))
	}
	if ctx.Repo.Repository != nil && repoID != 0 && ctx.Repo.Repository.ID != repoID {
		u.Outcome("refused_other_repo")
		ctx.HTTPError(http.StatusNotFound)
		return
	}

	if unitType == unit.TypeInvalid { // unlinked attachment can only be accessed by the uploader
		if !(ctx.IsSigned && attach.UploaderID == ctx.Doer.ID) { // We block if not the uploader
			u.Outcome("refused_not_uploader")
			ctx.HTTPError(http.StatusNotFound)
			return
		}
	} else { // If we have the linked type, we need to check access
		var (
			perm access_model.Permission
			repo = ctx.Repo.Repository
		)
		if repo == nil {
			repo, err = repo_model.GetRepositoryByID(ctx, repoID)
			if err != nil {
				u.Fail(err)
				ctx.ServerError("GetRepositoryByID", err)
				return
			}
			perm, err = access_model.GetDoerRepoPermission(ctx, repo, ctx.Doer)
			if err != nil {
				u.Fail(err)
				ctx.ServerError("GetDoerRepoPermission", err)
				return
			}
		} else {
			perm = ctx.Repo.Permission
		}

		u.Set(attribute.Bool("doer_can_read_linked_unit", perm.CanRead(unitType)),
			attribute.Bool("doer_can_write_releases", perm.CanWrite(unit.TypeReleases)))
		if !perm.CanRead(unitType) {
			u.Outcome("refused_no_read_access")
			ctx.HTTPError(http.StatusNotFound)
			return
		}

		// Draft release attachments must not be exposed to anyone without write
		// access, matching the API-side canAccessReleaseDraft gate. Otherwise the
		// UUID-based web endpoints would leak draft attachments to any recipient of
		// the (leaked) download URL.
		if unitType == unit.TypeReleases && attach.ReleaseID != 0 && !perm.CanWrite(unit.TypeReleases) {
			rel, err := repo_model.GetReleaseByID(ctx, attach.ReleaseID)
			if err != nil {
				u.Fail(err)
				ctx.ServerError("GetReleaseByID", err)
				return
			}
			u.Set(attribute.Bool("attachment_release_is_draft", rel.IsDraft))
			if rel.IsDraft {
				u.Outcome("refused_draft_release")
				ctx.HTTPError(http.StatusNotFound)
				return
			}
		}

		if requiredScope, ok := attachmentReadScope(unitType); ok {
			context.CheckTokenScopes(ctx, repo, requiredScope)
			if ctx.Written() {
				u.Outcome("refused_token_scope")
				return
			}
		}
	}

	u.Outcome("served")
	if err := attach.IncreaseDownloadCount(ctx); err != nil {
		u.Outcome("error")
		u.Fail(err)
		ctx.ServerError("IncreaseDownloadCount", err)
		return
	}

	if setting.Attachment.Storage.ServeDirect() {
		// If we have a signed url (S3, object storage), redirect to this directly.
		u, err := storage.Attachments.ServeDirectURL(attach.RelativePath(), attach.Name, ctx.Req.Method, nil)

		if u != nil && err == nil {
			ctx.Redirect(u.String())
			return
		}
	}

	if httpcache.HandleGenericETagPrivateCache(ctx.Req, ctx.Resp, `"`+attach.UUID+`"`, attach.CreatedUnix.AsTimePtr()) {
		return
	}

	// If we have matched and access to release or issue
	fr, err := storage.Attachments.Open(attach.RelativePath())
	if err != nil {
		u.Outcome("error")
		u.Fail(err)
		ctx.ServerError("Open", err)
		return
	}
	defer fr.Close()

	httplib.ServeUserContentByFile(ctx.Req, ctx.Resp, fr, httplib.ServeHeaderOptions{Filename: attach.Name})
}

// GetAttachment serve attachments
func GetAttachment(ctx *context.Context) {
	ServeAttachment(ctx, ctx.PathParam("uuid"))
}
