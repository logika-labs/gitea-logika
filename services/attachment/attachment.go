// Copyright 2021 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package attachment

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path"
	"strings"
	"uuid"

	"gitea.dev/models/db"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/storage"
	"gitea.dev/modules/util"
	"gitea.dev/services/context/upload"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/services/attachment")

// NewAttachment creates a new attachment object, but do not verify.
func NewAttachment(ctx context.Context, attach *repo_model.Attachment, file io.Reader, size int64) (_ *repo_model.Attachment, err error) {
	ctx, span := tracer.Start(ctx, "attachment_store", trace.WithAttributes(
		attribute.Int64("repo_id", attach.RepoID),
		attribute.Int64("actor_id", attach.UploaderID),
		attribute.Int64("file_size_declared", size),
	))
	defer func() {
		outcome := "stored"
		if err != nil {
			outcome = "failed"
			if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
				outcome = "refused_too_large"
			}
		} else {
			span.SetAttributes(attribute.Int64("attachment_id", attach.ID), attribute.Int64("stored_size", attach.Size))
		}
		span.SetAttributes(attribute.String("outcome", outcome))
		if outcome == "refused_too_large" {
			span.End()
			return
		}
		endSpan(span, err)
	}()
	if attach.RepoID == 0 {
		return nil, fmt.Errorf("attachment %s should belong to a repository", attach.Name)
	}

	err = db.WithTx(ctx, func(ctx context.Context) error {
		attach.UUID = uuid.New().String()
		size, err := storage.Attachments.Save(attach.RelativePath(), file, size)
		if err != nil {
			return fmt.Errorf("Attachments.Save: %w", err)
		}
		attach.Size = size
		return db.Insert(ctx, attach)
	})

	return attach, err
}

type UploaderFile struct {
	rd         io.ReadCloser
	size       int64
	respWriter http.ResponseWriter
}

func NewLimitedUploaderKnownSize(r io.Reader, size int64) *UploaderFile {
	return &UploaderFile{rd: io.NopCloser(r), size: size}
}

func NewLimitedUploaderMaxBytesReader(r io.ReadCloser, w http.ResponseWriter) *UploaderFile {
	return &UploaderFile{rd: r, size: -1, respWriter: w}
}

type UploadAttachmentFunc func(ctx context.Context, file *UploaderFile, attach *repo_model.Attachment) (*repo_model.Attachment, error)

func UploadAttachmentForIssue(ctx context.Context, file *UploaderFile, attach *repo_model.Attachment) (*repo_model.Attachment, error) {
	return uploadAttachment(ctx, "issue", file, setting.Attachment.AllowedTypes, setting.Attachment.MaxSize<<20, attach)
}

func UploadAttachmentForRelease(ctx context.Context, file *UploaderFile, attach *repo_model.Attachment) (*repo_model.Attachment, error) {
	// FIXME: although the release attachment has different settings from the issue attachment,
	// it still uses the same attachment table, the same storage and the same upload logic
	// So if the "issue attachment [attachment]" is not enabled, it will also affect the release attachment, which is not expected.
	return uploadAttachment(ctx, "release", file, setting.Repository.Release.AllowedTypes, setting.Repository.Release.FileMaxSize<<20, attach)
}

func uploadAttachment(ctx context.Context, kind string, file *UploaderFile, allowedTypes string, maxFileSize int64, attach *repo_model.Attachment) (_ *repo_model.Attachment, err error) {
	ctx, span := tracer.Start(ctx, "attachment_upload", trace.WithAttributes(
		attribute.String("attachment_kind", kind),
		attribute.Int64("repo_id", attach.RepoID),
		attribute.Int64("actor_id", attach.UploaderID),
		attribute.Int64("file_size_declared", file.size),
		attribute.Int64("max_file_size", maxFileSize),
		attribute.StringSlice("allowed_types", allowedTypeList(allowedTypes)),
		attribute.String("file_ext", strings.ToLower(path.Ext(attach.Name))),
	))
	outcome := "failed"
	defer func() {
		span.SetAttributes(attribute.String("outcome", outcome))
		if outcome != "failed" {
			span.End()
			return
		}
		endSpan(span, err)
	}()

	src := file.rd
	if file.size < 0 {
		src = http.MaxBytesReader(file.respWriter, src, maxFileSize)
	}
	buf := make([]byte, 1024)
	n, _ := util.ReadAtMost(src, buf)
	buf = buf[:n]
	if len(buf) > 1 {
		if mimeType, _, err := mime.ParseMediaType(http.DetectContentType(buf)); err == nil {
			span.SetAttributes(attribute.String("detected_mime", mimeType))
		}
	}

	if err := upload.Verify(buf, attach.Name, allowedTypes); err != nil {
		if upload.IsErrFileTypeForbidden(err) {
			outcome = "refused_type"
		}
		return nil, err
	}

	if maxFileSize >= 0 && file.size > maxFileSize {
		outcome = "refused_too_large"
		return nil, util.ErrorWrap(util.ErrContentTooLarge, "attachment exceeds limit %d", maxFileSize)
	}

	attach, err = NewAttachment(ctx, attach, io.MultiReader(bytes.NewReader(buf), src), file.size)
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		outcome = "refused_too_large"
		span.SetAttributes(attribute.Bool("read_limit_exceeded", true))
		return nil, util.ErrorWrap(util.ErrContentTooLarge, "attachment exceeds limit %d", maxFileSize)
	}
	if err == nil {
		outcome = "stored"
		span.SetAttributes(attribute.Int64("attachment_id", attach.ID), attribute.Int64("stored_size", attach.Size))
	}
	return attach, err
}

// allowedTypeList is the allow-list as configured, for the log: the entries split and lower-cased, nothing matched.
func allowedTypeList(allowedTypes string) []string {
	list := []string{}
	for entry := range strings.SplitSeq(strings.ReplaceAll(allowedTypes, "|", ","), ",") {
		if entry = strings.ToLower(strings.TrimSpace(entry)); entry != "" {
			list = append(list, entry)
		}
	}
	return list
}

// UpdateAttachment updates an attachment, verifying that its name is among the allowed types.
func UpdateAttachment(ctx context.Context, allowedTypes string, attach *repo_model.Attachment) (err error) {
	ctx, span := tracer.Start(ctx, "attachment_update", trace.WithAttributes(
		attribute.Int64("attachment_id", attach.ID),
		attribute.Int64("repo_id", attach.RepoID),
		attribute.StringSlice("allowed_types", allowedTypeList(allowedTypes)),
		attribute.String("file_ext", strings.ToLower(path.Ext(attach.Name))),
	))
	outcome := "failed"
	defer func() {
		span.SetAttributes(attribute.String("outcome", outcome))
		if outcome != "failed" {
			span.End()
			return
		}
		endSpan(span, err)
	}()
	if err := upload.Verify(nil, attach.Name, allowedTypes); err != nil {
		if upload.IsErrFileTypeForbidden(err) {
			outcome = "refused_type"
		}
		return err
	}

	if err = repo_model.UpdateAttachment(ctx, attach); err != nil {
		return err
	}
	outcome = "updated"
	return nil
}

func endSpan(span trace.Span, err error) {
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.End()
}
