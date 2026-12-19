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
	"gitea.dev/routers/web/repo/repotrace"
	"gitea.dev/services/attachment"
	"gitea.dev/services/context"
	"gitea.dev/services/context/upload"
	repo_service "gitea.dev/services/repository"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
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
	span := repotrace.StartUserAction(ctx, "attachment_upload_issue")
	defer span.End()

	uploadAttachment(ctx, ctx.Repo.Repository.ID, attachment.UploadAttachmentForIssue)
}

// UploadReleaseAttachment response for uploading release attachments
func UploadReleaseAttachment(ctx *context.Context) {
	span := repotrace.StartUserAction(ctx, "attachment_upload_release")
	defer span.End()

	uploadAttachment(ctx, ctx.Repo.Repository.ID, attachment.UploadAttachmentForRelease)
}

// UploadAttachment response for uploading attachments
func uploadAttachment(ctx *context.Context, repoID int64, uploadFunc attachment.UploadAttachmentFunc) {
	h := repotrace.CurrentRepoHandler(ctx)
	h.Span.SetAttributes(attribute.Bool("attachments_enabled", setting.Attachment.Enabled))
	if !setting.Attachment.Enabled {
		h.Refuse("attachments_disabled")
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
			h.Refuse("file_type_forbidden")
			ctx.HTTPError(http.StatusBadRequest, err.Error())
			return
		}
		ctx.ServerError("uploadAttachment(uploadFunc)", err)
		return
	}

	h.Span.SetAttributes(attribute.Int64("attachment_id", attach.ID))
	if stored, err := repo_model.GetAttachmentByUUID(ctx, attach.UUID); err == nil {
		h.Span.SetAttributes(attribute.Int64("attachment_repo_id_after", stored.RepoID), attribute.Int64("attachment_uploader_id", stored.UploaderID))
	}
	log.Trace("New attachment uploaded: %s", attach.UUID)
	ctx.JSON(http.StatusOK, map[string]string{
		"uuid": attach.UUID,
	})
}

func DeletePendingAttachment(ctx *context.Context) {
	span := repotrace.StartUserAction(ctx, "attachment_delete_pending")
	defer span.End()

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
	span.Span.SetAttributes(attribute.Int64("attachment_id", attach.ID), attribute.Int64("attachment_repo_id", attach.RepoID),
		attribute.Int64("attachment_uploader_id", attach.UploaderID), attribute.Bool("attachment_is_linked", attach.IsLinked()))
	if !canDelete {
		span.Refuse("not_allowed")
		ctx.HTTPError(http.StatusForbidden)
		return
	}
	err = repo_model.DeleteAttachment(ctx, attach, true)
	if err != nil {
		ctx.ServerError("DeleteAttachment", err)
		return
	}
	if _, err = repo_model.GetAttachmentByUUID(ctx, attach.UUID); err == nil || repo_model.IsErrAttachmentNotExist(err) {
		span.Span.SetAttributes(attribute.Bool("attachment_exists_after", err == nil))
	}
	ctx.JSON(http.StatusOK, map[string]string{
		"uuid": attach.UUID,
	})
}

// ServeAttachment serve attachments with the given UUID
func ServeAttachment(ctx *context.Context, uuid string) {
	attach, err := repo_model.GetAttachmentByUUID(ctx, uuid)
	if err != nil {
		if repo_model.IsErrAttachmentNotExist(err) {
			ctx.HTTPError(http.StatusNotFound)
		} else {
			ctx.ServerError("GetAttachmentByUUID", err)
		}
		return
	}

	unitType, repoID, err := repo_service.GetAttachmentLinkedTypeAndRepoID(ctx, attach)
	if err != nil {
		ctx.ServerError("GetAttachmentLinkedTypeAndRepoID", err)
		return
	}
	if repoID == 0 {
		repoID = attach.RepoID
	}
	span := trace.SpanFromContext(ctx)
	span.SetAttributes(
		attribute.Int64("attachment_id", attach.ID),
		attribute.Int64("attachment_repo_id", repoID),
		attribute.Int64("attachment_uploader_id", attach.UploaderID),
		attribute.Int64("attachment_unit_type", int64(unitType)),
	)
	if ctx.Repo.Repository != nil && repoID != 0 && ctx.Repo.Repository.ID != repoID {
		ctx.HTTPError(http.StatusNotFound)
		return
	}

	if unitType == unit.TypeInvalid { // unlinked attachment can only be accessed by the uploader
		if !(ctx.IsSigned && attach.UploaderID == ctx.Doer.ID) { // We block if not the uploader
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
				ctx.ServerError("GetRepositoryByID", err)
				return
			}
			perm, err = access_model.GetDoerRepoPermission(ctx, repo, ctx.Doer)
			if err != nil {
				ctx.ServerError("GetDoerRepoPermission", err)
				return
			}
		} else {
			perm = ctx.Repo.Permission
		}

		span.SetAttributes(attribute.Int64("attachment_unit_access_mode", int64(perm.UnitAccessMode(unitType))))
		if !perm.CanRead(unitType) {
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
				ctx.ServerError("GetReleaseByID", err)
				return
			}
			span.SetAttributes(attribute.Bool("attachment_release_is_draft", rel.IsDraft))
			if rel.IsDraft {
				ctx.HTTPError(http.StatusNotFound)
				return
			}
		}

		if requiredScope, ok := attachmentReadScope(unitType); ok {
			context.CheckTokenScopes(ctx, repo, requiredScope)
			if ctx.Written() {
				return
			}
		}
	}

	if err := attach.IncreaseDownloadCount(ctx); err != nil {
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
		ctx.ServerError("Open", err)
		return
	}
	defer fr.Close()

	httplib.ServeUserContentByFile(ctx.Req, ctx.Resp, fr, httplib.ServeHeaderOptions{Filename: attach.Name})
}

// GetAttachment serve attachments
func GetAttachment(ctx *context.Context) {
	span := repotrace.StartPageView(ctx, "attachment")
	defer span.End()

	ServeAttachment(ctx, ctx.PathParam("uuid"))
}
