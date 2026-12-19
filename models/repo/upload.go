// Copyright 2016 The Gogs Authors. All rights reserved.
// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"context"
	"fmt"
	"io"
	"mime/multipart"
	"os"
	"path/filepath"
	"uuid"

	"gitea.dev/models/db"
	"gitea.dev/modules/log"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// ErrUploadNotExist represents a "UploadNotExist" kind of error.
type ErrUploadNotExist struct {
	ID   int64
	UUID string
}

// IsErrUploadNotExist checks if an error is a ErrUploadNotExist.
func IsErrUploadNotExist(err error) bool {
	_, ok := err.(ErrUploadNotExist)
	return ok
}

func (err ErrUploadNotExist) Error() string {
	return fmt.Sprintf("attachment does not exist [id: %d, uuid: %s]", err.ID, err.UUID)
}

func (err ErrUploadNotExist) Unwrap() error {
	return util.ErrNotExist
}

// Upload represent a uploaded file to a repo to be deleted when moved
type Upload struct {
	ID   int64  `xorm:"pk autoincr"`
	UUID string `xorm:"uuid UNIQUE"`
	Name string
}

func init() {
	db.RegisterModel(new(Upload))
}

// LocalPath returns where uploads are temporarily stored in local file system based on given UUID.
func (upload *Upload) LocalPath() string {
	uuid := upload.UUID
	return setting.AppDataTempDir("repo-uploads").JoinPath(uuid[0:1], uuid[1:2], uuid)
}

// NewUpload creates a new upload object.
func NewUpload(ctx context.Context, name string, buf []byte, file multipart.File) (_ *Upload, err error) {
	upload := &Upload{
		UUID: uuid.New().String(),
		Name: name,
	}
	ctx, span := tracer.Start(ctx, "repo_upload_create")
	outcome := "failed"
	var written int64
	defer func() {
		span.SetAttributes(attribute.Int64("upload_bytes_written", written))
		if err == nil {
			var sizeAfter int64 = -1
			if fi, statErr := os.Stat(upload.LocalPath()); statErr == nil {
				sizeAfter = fi.Size()
			}
			span.SetAttributes(
				attribute.Int64("upload_rows_after", countSQL(ctx, "SELECT COUNT(*) FROM `upload` WHERE uuid = ?", upload.UUID)),
				attribute.Int64("upload_file_size_after", sizeAfter),
			)
		}
		endSpan(span, outcome, err)
	}()

	localPath := upload.LocalPath()
	if err = os.MkdirAll(filepath.Dir(localPath), os.ModePerm); err != nil {
		return nil, fmt.Errorf("MkdirAll: %w", err)
	}

	fw, err := os.Create(localPath)
	if err != nil {
		return nil, fmt.Errorf("Create: %w", err)
	}
	defer fw.Close()

	n, err := fw.Write(buf)
	written += int64(n)
	if err != nil {
		return nil, fmt.Errorf("Write: %w", err)
	}
	copied, err := io.Copy(fw, file)
	written += copied
	if err != nil {
		return nil, fmt.Errorf("Copy: %w", err)
	}

	if _, err = db.GetEngine(ctx).Insert(upload); err != nil {
		return nil, err
	}
	outcome = "done"
	return upload, nil
}

// GetUploadByUUID returns the Upload by UUID
func GetUploadByUUID(ctx context.Context, uuid string) (*Upload, error) {
	upload := &Upload{}
	has, err := db.GetEngine(ctx).Where("uuid=?", uuid).Get(upload)
	if err != nil {
		return nil, err
	} else if !has {
		return nil, ErrUploadNotExist{0, uuid}
	}
	return upload, nil
}

// GetUploadsByUUIDs returns multiple uploads by UUIDS
func GetUploadsByUUIDs(ctx context.Context, uuids []string) ([]*Upload, error) {
	if len(uuids) == 0 {
		return []*Upload{}, nil
	}

	// Silently drop invalid uuids.
	uploads := make([]*Upload, 0, len(uuids))
	return uploads, db.GetEngine(ctx).In("uuid", uuids).Find(&uploads)
}

// DeleteUploads deletes multiple uploads
func DeleteUploads(ctx context.Context, uploads ...*Upload) (err error) {
	ctx, span := startUploadDelete(ctx, "given")
	outcome := "failed"
	defer func() { endUploadDelete(span, outcome, err) }()
	outcome, err = deleteUploads(ctx, span, uploads)
	return err
}

func startUploadDelete(ctx context.Context, lookup string) (context.Context, trace.Span) {
	return tracer.Start(ctx, "repo_upload_delete", trace.WithAttributes(attribute.String("upload_lookup", lookup)))
}

func endUploadDelete(span trace.Span, outcome string, err error) {
	if err == nil && outcome == "partial" {
		span.SetStatus(codes.Error, "upload files left behind")
	}
	endSpan(span, outcome, err)
}

func deleteUploads(ctx context.Context, span trace.Span, uploads []*Upload) (outcome string, err error) {
	span.SetAttributes(attribute.Int("uploads_requested", len(uploads)))
	if len(uploads) == 0 {
		return "skipped_empty", nil
	}

	ids := make([]int64, len(uploads))
	for i := range uploads {
		ids[i] = uploads[i].ID
	}
	defer func() {
		left, countErr := db.GetEngine(ctx).In("id", ids).Count(new(Upload))
		if countErr != nil {
			left = -1
		}
		var filesLeft int
		for _, upload := range uploads {
			if _, statErr := os.Stat(upload.LocalPath()); statErr == nil {
				filesLeft++
			}
		}
		span.SetAttributes(attribute.Int64("upload_rows_left", left), attribute.Int("upload_files_left", filesLeft))
	}()
	if err = db.DeleteByIDs[Upload](ctx, ids...); err != nil {
		return "failed", fmt.Errorf("delete uploads: %w", err)
	}

	outcome = "done"
	for _, upload := range uploads {
		localPath := upload.LocalPath()
		if err := util.RemoveWithRetry(localPath); err != nil {
			// just continue, don't fail the whole operation if a file is missing (removed by others)
			log.Error("unable to remove upload file %s: %v", localPath, err)
			span.RecordError(err)
			outcome = "partial"
		}
	}

	return outcome, nil
}

// DeleteUploadByUUID deletes a upload by UUID
func DeleteUploadByUUID(ctx context.Context, uuid string) (err error) {
	ctx, span := startUploadDelete(ctx, "uuid")
	span.SetAttributes(attribute.Int64("upload_rows_for_uuid_before", countSQL(ctx, "SELECT COUNT(*) FROM `upload` WHERE uuid = ?", uuid)))
	outcome := "failed"
	defer func() { endUploadDelete(span, outcome, err) }()
	upload, err := GetUploadByUUID(ctx, uuid)
	if err != nil {
		if IsErrUploadNotExist(err) {
			outcome = "skipped_absent"
			return nil
		}
		return fmt.Errorf("GetUploadByUUID: %w", err)
	}

	if outcome, err = deleteUploads(ctx, span, []*Upload{upload}); err != nil {
		return fmt.Errorf("DeleteUpload: %w", err)
	}

	return nil
}
