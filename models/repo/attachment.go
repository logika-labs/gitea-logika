// Copyright 2017 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"

	"gitea.dev/models/db"
	"gitea.dev/modules/httplib"
	"gitea.dev/modules/log"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/storage"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"xorm.io/builder"
)

// Attachment represent a attachment of issue/comment/release.
type Attachment struct {
	ID                int64  `xorm:"pk autoincr"`
	UUID              string `xorm:"uuid UNIQUE"`
	RepoID            int64  `xorm:"INDEX"`           // this should not be zero
	IssueID           int64  `xorm:"INDEX"`           // maybe zero when creating
	ReleaseID         int64  `xorm:"INDEX"`           // maybe zero when creating
	UploaderID        int64  `xorm:"INDEX DEFAULT 0"` // Notice: will be zero before this column added
	CommentID         int64  `xorm:"INDEX"`
	Name              string
	DownloadCount     int64              `xorm:"DEFAULT 0"`
	Size              int64              `xorm:"DEFAULT 0"`
	CreatedUnix       timeutil.TimeStamp `xorm:"created"`
	CustomDownloadURL string             `xorm:"-"`
}

func init() {
	db.RegisterModel(new(Attachment))
}

func (a *Attachment) IsLinked() bool {
	return a.IssueID > 0 || a.ReleaseID > 0 || a.CommentID > 0
}

// IncreaseDownloadCount is update download count + 1
func (a *Attachment) IncreaseDownloadCount(ctx context.Context) (err error) {
	ctx, span := tracer.Start(ctx, "attachment_download_count", trace.WithAttributes(
		attribute.Int64("attachment_id", a.ID),
		attribute.Int64("repo_id", a.RepoID),
		attribute.Int64("download_count_before", countSQL(ctx, "SELECT download_count FROM `attachment` WHERE id = ?", a.ID)),
	))
	outcome := "failed"
	defer func() {
		if err == nil {
			span.SetAttributes(attribute.Int64("download_count_after", countSQL(ctx, "SELECT download_count FROM `attachment` WHERE id = ?", a.ID)))
		}
		endSpan(span, outcome, err)
	}()
	res, err := db.GetEngine(ctx).Exec("UPDATE `attachment` SET download_count=download_count+1 WHERE id=?", a.ID)
	if err != nil {
		return fmt.Errorf("increase attachment count: %w", err)
	}
	affected, _ := res.RowsAffected()
	span.SetAttributes(attribute.Int64("attachment_rows_affected", affected))
	outcome = "done"
	return nil
}

// AttachmentRelativePath returns the relative path
func AttachmentRelativePath(uuid string) string {
	return path.Join(uuid[0:1], uuid[1:2], uuid)
}

// RelativePath returns the relative path of the attachment
func (a *Attachment) RelativePath() string {
	return AttachmentRelativePath(a.UUID)
}

// DownloadURL returns the download url of the attached file
func (a *Attachment) DownloadURL(optCtx ...context.Context) string {
	// mail template doesn't have context, so we need to use a default one
	ctx := util.OptionalArg(optCtx, context.TODO())
	if a.CustomDownloadURL != "" {
		return a.CustomDownloadURL
	}
	return httplib.MakeAbsoluteURL(ctx, setting.AppSubURL+"/attachments/"+url.PathEscape(a.UUID))
}

// ErrAttachmentNotExist represents a "AttachmentNotExist" kind of error.
type ErrAttachmentNotExist struct {
	ID   int64
	UUID string
}

// IsErrAttachmentNotExist checks if an error is a ErrAttachmentNotExist.
func IsErrAttachmentNotExist(err error) bool {
	_, ok := err.(ErrAttachmentNotExist)
	return ok
}

func (err ErrAttachmentNotExist) Error() string {
	return fmt.Sprintf("attachment does not exist [id: %d, uuid: %s]", err.ID, err.UUID)
}

func (err ErrAttachmentNotExist) Unwrap() error {
	return util.ErrNotExist
}

// GetAttachmentByID returns attachment by given id
func GetAttachmentByID(ctx context.Context, id int64) (*Attachment, error) {
	attach := &Attachment{}
	if has, err := db.GetEngine(ctx).ID(id).Get(attach); err != nil {
		return nil, err
	} else if !has {
		return nil, ErrAttachmentNotExist{ID: id, UUID: ""}
	}
	return attach, nil
}

// GetAttachmentByUUID returns attachment by given UUID.
func GetAttachmentByUUID(ctx context.Context, uuid string) (*Attachment, error) {
	attach := &Attachment{}
	has, err := db.GetEngine(ctx).Where("uuid=?", uuid).Get(attach)
	if err != nil {
		return nil, err
	} else if !has {
		return nil, ErrAttachmentNotExist{0, uuid}
	}
	return attach, nil
}

// GetAttachmentsByUUIDs returns attachment by given UUID list.
func GetAttachmentsByUUIDs(ctx context.Context, uuids []string) ([]*Attachment, error) {
	if len(uuids) == 0 {
		return []*Attachment{}, nil
	}

	// Silently drop invalid uuids.
	attachments := make([]*Attachment, 0, len(uuids))
	return attachments, db.GetEngine(ctx).In("uuid", uuids).Find(&attachments)
}

// ExistAttachmentsByUUID returns true if attachment exists with the given UUID
func ExistAttachmentsByUUID(ctx context.Context, uuid string) (bool, error) {
	return db.GetEngine(ctx).Where("`uuid`=?", uuid).Exist(new(Attachment))
}

// GetAttachmentsByIssueID returns all attachments of an issue.
func GetAttachmentsByIssueID(ctx context.Context, issueID int64) ([]*Attachment, error) {
	if issueID == 0 { // unsaved issue, would match every issue-less attachment
		return []*Attachment{}, nil
	}
	attachments := make([]*Attachment, 0, 10)
	return attachments, db.GetEngine(ctx).Where("issue_id = ? AND comment_id = 0", issueID).Find(&attachments)
}

// GetAttachmentsByIssueIDImagesLatest returns the latest image attachments of an issue.
func GetAttachmentsByIssueIDImagesLatest(ctx context.Context, issueID int64) ([]*Attachment, error) {
	attachments := make([]*Attachment, 0, 5)
	return attachments, db.GetEngine(ctx).Where(`issue_id = ? AND (name like '%.apng'
		OR name like '%.avif'
		OR name like '%.bmp'
		OR name like '%.gif'
		OR name like '%.jpg'
		OR name like '%.jpeg'
		OR name like '%.jxl'
		OR name like '%.png'
		OR name like '%.svg'
		OR name like '%.webp')`, issueID).Desc("comment_id").Limit(5).Find(&attachments)
}

// GetAttachmentsByCommentID returns all attachments if comment by given ID.
func GetAttachmentsByCommentID(ctx context.Context, commentID int64) ([]*Attachment, error) {
	attachments := make([]*Attachment, 0, 10)
	return attachments, db.GetEngine(ctx).Where("comment_id=?", commentID).Find(&attachments)
}

// GetAttachmentByReleaseIDFileName returns attachment by given releaseId and fileName.
func GetAttachmentByReleaseIDFileName(ctx context.Context, releaseID int64, fileName string) (*Attachment, error) {
	attach, has, err := db.Get[Attachment](ctx, builder.Eq{"release_id": releaseID, "`name`": fileName})
	if err != nil {
		return nil, err
	} else if !has {
		return nil, err
	}
	return attach, nil
}

func GetUnlinkedAttachmentsByUserID(ctx context.Context, userID int64) ([]*Attachment, error) {
	attachments := make([]*Attachment, 0, 10)
	return attachments, db.GetEngine(ctx).Where("uploader_id = ? AND issue_id = 0 AND release_id = 0 AND comment_id = 0", userID).Find(&attachments)
}

// DeleteAttachment deletes the given attachment and optionally the associated file.
func DeleteAttachment(ctx context.Context, a *Attachment, remove bool) error {
	_, err := DeleteAttachments(ctx, []*Attachment{a}, remove)
	return err
}

// DeleteAttachments deletes the given attachments and optionally the associated files.
func DeleteAttachments(ctx context.Context, attachments []*Attachment, remove bool) (int, error) {
	return deleteAttachments(ctx, "ids", 0, func(context.Context) ([]*Attachment, error) { return attachments, nil }, remove)
}

func deleteAttachments(ctx context.Context, scope string, scopeID int64, load func(context.Context) ([]*Attachment, error), remove bool) (n int, err error) {
	ctx, span := tracer.Start(ctx, "attachment_delete", trace.WithAttributes(
		attribute.String("attachment_scope", scope),
		attribute.Int64("attachment_scope_id", scopeID),
		attribute.Bool("attachment_remove_files", remove),
	))
	outcome := "failed"
	var ids []int64
	var filesDeleted, filesMissing int
	defer func() {
		if remove {
			span.SetAttributes(attribute.Int("attachment_files_deleted", filesDeleted), attribute.Int("attachment_files_missing", filesMissing))
		}
		if len(ids) > 0 {
			left, countErr := db.GetEngine(ctx).In("id", ids).Count(new(Attachment))
			if countErr != nil {
				left = -1
			}
			span.SetAttributes(attribute.Int64("attachment_rows_left", left))
		}
		switch scope {
		case "issue":
			span.SetAttributes(attribute.Int64("attachment_scope_rows_left", countSQL(ctx, "SELECT COUNT(*) FROM `attachment` WHERE issue_id = ? AND comment_id = 0", scopeID)))
		case "comment":
			span.SetAttributes(attribute.Int64("attachment_scope_rows_left", countSQL(ctx, "SELECT COUNT(*) FROM `attachment` WHERE comment_id = ?", scopeID)))
		}
		endSpan(span, outcome, err)
	}()

	attachments, err := load(ctx)
	if err != nil {
		return 0, err
	}
	span.SetAttributes(attribute.Int("attachments_to_delete", len(attachments)))
	if len(attachments) == 0 {
		outcome = "skipped_empty"
		return 0, nil
	}

	ids = make([]int64, 0, len(attachments))
	for _, a := range attachments {
		ids = append(ids, a.ID)
	}

	cnt, err := db.GetEngine(ctx).In("id", ids).NoAutoCondition().Delete(attachments[0])
	if err != nil {
		return 0, err
	}
	span.SetAttributes(attribute.Int64("attachment_rows_deleted", cnt))

	if remove {
		for i, a := range attachments {
			if err = storage.Attachments.Delete(a.RelativePath()); err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					return i, err
				}
				err = nil
				filesMissing++
				log.Warn("Attachment file not found when deleting: %s", a.RelativePath())
				continue
			}
			filesDeleted++
		}
	}
	outcome = "done"
	return int(cnt), nil
}

// DeleteAttachmentsByIssue deletes all attachments associated with the given issue.
func DeleteAttachmentsByIssue(ctx context.Context, issueID int64, remove bool) (int, error) {
	return deleteAttachments(ctx, "issue", issueID, func(ctx context.Context) ([]*Attachment, error) {
		return GetAttachmentsByIssueID(ctx, issueID)
	}, remove)
}

// DeleteAttachmentsByComment deletes all attachments associated with the given comment.
func DeleteAttachmentsByComment(ctx context.Context, commentID int64, remove bool) (int, error) {
	return deleteAttachments(ctx, "comment", commentID, func(ctx context.Context) ([]*Attachment, error) {
		return GetAttachmentsByCommentID(ctx, commentID)
	}, remove)
}

// UpdateAttachmentByUUID Updates attachment via uuid
func UpdateAttachmentByUUID(ctx context.Context, attach *Attachment, cols ...string) error {
	if attach.UUID == "" {
		return errors.New("attachment uuid should be not blank")
	}
	return updateAttachmentRow(ctx, "uuid", attach, cols, func(ctx context.Context) (int64, error) {
		return db.GetEngine(ctx).Where("uuid=?", attach.UUID).Cols(cols...).Update(attach)
	})
}

// UpdateAttachment updates the given attachment in database
func UpdateAttachment(ctx context.Context, atta *Attachment) error {
	cols := []string{"name", "issue_id", "release_id", "comment_id", "download_count"}
	sess := db.GetEngine(ctx).Cols(cols...)
	key := "uuid"
	if atta.ID != 0 && atta.UUID == "" {
		sess = sess.ID(atta.ID)
		key = "id"
	} else {
		// Use uuid only if id is not set and uuid is set
		sess = sess.Where("uuid = ?", atta.UUID)
	}
	return updateAttachmentRow(ctx, key, atta, cols, func(context.Context) (int64, error) { return sess.Update(atta) })
}

func updateAttachmentRow(ctx context.Context, key string, atta *Attachment, cols []string, update func(context.Context) (int64, error)) (err error) {
	ctx, span := tracer.Start(ctx, "attachment_row_update", trace.WithAttributes(
		attribute.String("attachment_update_key", key),
		attribute.Int64("attachment_id", atta.ID),
		attribute.StringSlice("attachment_columns", cols),
	))
	where, arg := "uuid = ?", any(atta.UUID)
	if key == "id" {
		where, arg = "id = ?", any(atta.ID)
	}
	for _, col := range cols {
		switch col {
		case "repo_id":
			span.SetAttributes(attribute.Int64("attachment_repo_id_requested", atta.RepoID))
		case "issue_id":
			span.SetAttributes(attribute.Int64("attachment_issue_id_requested", atta.IssueID))
		case "release_id":
			span.SetAttributes(attribute.Int64("attachment_release_id_requested", atta.ReleaseID))
		case "comment_id":
			span.SetAttributes(attribute.Int64("attachment_comment_id_requested", atta.CommentID))
		case "name":
			span.SetAttributes(attribute.Int("attachment_name_length_requested", len(atta.Name)))
		}
	}
	outcome := "failed"
	defer func() {
		if err == nil {
			span.SetAttributes(
				attribute.Int64("attachment_rows_for_key_after", countSQL(ctx, "SELECT COUNT(*) FROM `attachment` WHERE "+where, arg)),
				attribute.Int64("attachment_repo_id_after", countSQL(ctx, "SELECT repo_id FROM `attachment` WHERE "+where, arg)),
				attribute.Int64("attachment_issue_id_after", countSQL(ctx, "SELECT issue_id FROM `attachment` WHERE "+where, arg)),
				attribute.Int64("attachment_release_id_after", countSQL(ctx, "SELECT release_id FROM `attachment` WHERE "+where, arg)),
				attribute.Int64("attachment_comment_id_after", countSQL(ctx, "SELECT comment_id FROM `attachment` WHERE "+where, arg)),
				attribute.Int("attachment_name_length_after", len(readSQLString(ctx, "SELECT name FROM `attachment` WHERE "+where, arg))),
			)
		}
		endSpan(span, outcome, err)
	}()
	n, err := update(ctx)
	if err != nil {
		return err
	}
	span.SetAttributes(attribute.Int64("attachment_rows_updated", n))
	outcome = "done"
	return nil
}

// DeleteAttachmentsByRelease deletes all attachments associated with the given release.
func DeleteAttachmentsByRelease(ctx context.Context, releaseID int64) error {
	_, err := db.GetEngine(ctx).Where("release_id = ?", releaseID).Delete(&Attachment{})
	return err
}

// CountOrphanedAttachments returns the number of bad attachments
func CountOrphanedAttachments(ctx context.Context) (int64, error) {
	return db.GetEngine(ctx).Where("(issue_id > 0 and issue_id not in (select id from issue)) or (release_id > 0 and release_id not in (select id from `release`))").
		Count(new(Attachment))
}

// DeleteOrphanedAttachments delete all bad attachments
func DeleteOrphanedAttachments(ctx context.Context) error {
	_, err := db.GetEngine(ctx).Where("(issue_id > 0 and issue_id not in (select id from issue)) or (release_id > 0 and release_id not in (select id from `release`))").
		Delete(new(Attachment))
	return err
}
