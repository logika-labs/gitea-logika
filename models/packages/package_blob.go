// Copyright 2021 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package packages

import (
	"context"
	"strconv"
	"time"

	"gitea.dev/models/db"
	"gitea.dev/models/perm"
	"gitea.dev/models/unit"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/structs"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"xorm.io/builder"
)

// ErrPackageBlobNotExist indicates a package blob not exist error
var ErrPackageBlobNotExist = util.NewNotExistErrorf("package blob does not exist")

func init() {
	db.RegisterModel(new(PackageBlob))
}

// PackageBlob represents a package blob
type PackageBlob struct {
	ID          int64              `xorm:"pk autoincr"`
	Size        int64              `xorm:"NOT NULL DEFAULT 0"`
	HashMD5     string             `xorm:"hash_md5 char(32) UNIQUE(md5) INDEX NOT NULL"`
	HashSHA1    string             `xorm:"hash_sha1 char(40) UNIQUE(sha1) INDEX NOT NULL"`
	HashSHA256  string             `xorm:"hash_sha256 char(64) UNIQUE(sha256) INDEX NOT NULL"`
	HashSHA512  string             `xorm:"hash_sha512 char(128) UNIQUE(sha512) INDEX NOT NULL"`
	CreatedUnix timeutil.TimeStamp `xorm:"created INDEX NOT NULL"`
}

// GetOrInsertBlob inserts a blob. If the blob exists already the existing blob is returned
func GetOrInsertBlob(ctx context.Context, pb *PackageBlob) (_ *PackageBlob, _ bool, err error) {
	ctx, span := tracer.Start(ctx, "package_blob_insert", trace.WithAttributes(
		attribute.Int64("blob_size", pb.Size),
		attribute.Int("blob_md5_length", len(pb.HashMD5)),
		attribute.Int("blob_sha1_length", len(pb.HashSHA1)),
		attribute.Int("blob_sha256_length", len(pb.HashSHA256)),
		attribute.Int("blob_sha512_length", len(pb.HashSHA512)),
	))
	outcome := "failed"
	defer func() { endSpan(span, err, outcome) }()
	e := db.GetEngine(ctx)

	existing := &PackageBlob{}

	hashCond := builder.Eq{
		"size":        pb.Size,
		"hash_md5":    pb.HashMD5,
		"hash_sha1":   pb.HashSHA1,
		"hash_sha256": pb.HashSHA256,
		"hash_sha512": pb.HashSHA512,
	}

	has, err := e.Where(hashCond).Get(existing)
	if err != nil {
		return nil, false, err
	}
	if has {
		outcome = "existing"
		span.SetAttributes(attribute.Int64("blob_id", existing.ID))
		return existing, true, nil
	}
	if _, err = e.Insert(pb); err != nil {
		// Handle race condition: another request may have inserted the same blob
		// between our SELECT and INSERT. Retry the SELECT to get the existing blob.
		if has, _ = e.Where(hashCond).Get(existing); has {
			outcome = "existing_after_race"
			span.SetAttributes(attribute.Int64("blob_id", existing.ID))
			return existing, true, nil
		}
		return nil, false, err
	}
	outcome = "inserted"
	span.SetAttributes(attribute.Int64("blob_id", pb.ID))
	return pb, false, nil
}

// GetBlobByID gets a blob by id
func GetBlobByID(ctx context.Context, blobID int64) (*PackageBlob, error) {
	pb := &PackageBlob{}

	has, err := db.GetEngine(ctx).ID(blobID).Get(pb)
	if err != nil {
		return nil, err
	}
	if !has {
		return nil, ErrPackageBlobNotExist
	}
	return pb, nil
}

// ExistPackageBlobWithSHA returns if a package blob exists with the provided sha
func ExistPackageBlobWithSHA(ctx context.Context, blobSha256 string) (bool, error) {
	return db.GetEngine(ctx).Exist(&PackageBlob{
		HashSHA256: blobSha256,
	})
}

// FindExpiredUnreferencedBlobs gets all blobs without associated files older than the specific duration
func FindExpiredUnreferencedBlobs(ctx context.Context, olderThan time.Duration) ([]*PackageBlob, error) {
	pbs := make([]*PackageBlob, 0, 10)
	return pbs, db.GetEngine(ctx).
		Table("package_blob").
		Join("LEFT", "package_file", "package_file.blob_id = package_blob.id").
		Where("package_file.id IS NULL AND package_blob.created_unix < ?", time.Now().Add(-olderThan).Unix()).
		Find(&pbs)
}

// DeleteBlobByID deletes a blob by id
func DeleteBlobByID(ctx context.Context, blobID int64) (err error) {
	ctx, span := tracer.Start(ctx, "package_blob_delete", trace.WithAttributes(attribute.Int64("blob_id", blobID)))
	defer func() { endSpan(span, err, "done") }()
	if err := setCount(ctx, span, "blob_files_referencing", "package_file", "blob_id = ?", blobID); err != nil {
		return err
	}
	deleted, err := db.GetEngine(ctx).ID(blobID).Delete(&PackageBlob{})
	span.SetAttributes(attribute.Int64("blob_rows_deleted", deleted))
	return err
}

// GetTotalBlobSize returns the total blobs size in bytes
func GetTotalBlobSize(ctx context.Context) (int64, error) {
	return db.GetEngine(ctx).
		SumInt(&PackageBlob{}, "size")
}

// GetTotalUnreferencedBlobSize returns the total size of all unreferenced blobs in bytes
func GetTotalUnreferencedBlobSize(ctx context.Context) (int64, error) {
	return db.GetEngine(ctx).
		Table("package_blob").
		Join("LEFT", "package_file", "package_file.blob_id = package_blob.id").
		Where("package_file.id IS NULL").
		SumInt(&PackageBlob{}, "size")
}

// IsBlobAccessibleForUser tests if the user has access to the blob
func IsBlobAccessibleForUser(ctx context.Context, blobID int64, user *user_model.User, publicOnly bool) (accessible bool, err error) {
	ctx, span := tracer.Start(ctx, "package_blob_access_check", trace.WithAttributes(
		attribute.Int64("blob_id", blobID),
		attribute.Int64("actor_id", user.ID),
		attribute.Bool("actor_is_admin", user.IsAdmin),
		attribute.Bool("token_public_only", publicOnly),
	))
	defer func() { endSpan(span, err, util.Iif(accessible, "allowed", "refused_no_access")) }()
	// counted apart from the access query: whether the actor owns a package holding the blob
	owned, err := db.GetEngine(ctx).Table("package_file").
		Join("INNER", "package_version", "package_version.id = package_file.version_id").
		Join("INNER", "package", "package.id = package_version.package_id").
		Where("package_file.blob_id = ? AND package.owner_id = ?", blobID, user.ID).
		Exist()
	if err != nil {
		return false, err
	}
	span.SetAttributes(attribute.Bool("blob_owned_by_actor", owned), attribute.Bool("actor_is_restricted", user.IsRestricted))
	if err = setBlobOwnerAttrs(ctx, span, blobID, user.ID); err != nil {
		return false, err
	}
	return isBlobAccessibleForUser(ctx, blobID, user, publicOnly)
}

// setBlobOwnerAttrs logs, apart from the access query, the most open visibility among the owners of packages holding the blob
// and the highest access the actor's teams give in those owners
func setBlobOwnerAttrs(ctx context.Context, span trace.Span, blobID, actorID int64) error {
	var owners []struct {
		ID         int64
		Visibility structs.VisibleType
	}
	if err := db.GetEngine(ctx).Table("package_file").
		Join("INNER", "package_version", "package_version.id = package_file.version_id").
		Join("INNER", "package", "package.id = package_version.package_id").
		Join("INNER", "user", "`user`.id = package.owner_id").
		Where("package_file.blob_id = ?", blobID).
		Select("DISTINCT `user`.id, `user`.visibility").
		Find(&owners); err != nil {
		return err
	}
	visibility := "none"
	mostOpen := structs.VisibleTypePrivate
	ownerIDs := make([]int64, 0, len(owners))
	for _, o := range owners {
		mostOpen = min(mostOpen, o.Visibility) // public < limited < private
		ownerIDs = append(ownerIDs, o.ID)
	}
	if len(owners) > 0 {
		visibility = mostOpen.String()
	}
	var teamAccess, teamUnitAccess int64
	if len(ownerIDs) > 0 {
		if _, err := db.GetEngine(ctx).Table("team").Join("INNER", "team_user", "team_user.team_id = team.id").
			Where(builder.Eq{"team_user.uid": actorID}.And(builder.In("team_user.org_id", ownerIDs))).
			Select("COALESCE(MAX(team.authorize), 0)").Get(&teamAccess); err != nil {
			return err
		}
		if _, err := db.GetEngine(ctx).Table("team").Join("INNER", "team_user", "team_user.team_id = team.id").
			Join("INNER", "team_unit", "team_unit.team_id = team.id").
			Where(builder.Eq{"team_user.uid": actorID, "team_unit.type": unit.TypePackages}.And(builder.In("team_user.org_id", ownerIDs))).
			Select("COALESCE(MAX(team_unit.access_mode), 0)").Get(&teamUnitAccess); err != nil {
			return err
		}
	}
	span.SetAttributes(
		attribute.String("blob_owner_visibility", visibility),
		attribute.Int64("actor_org_team_access_max", max(teamAccess, teamUnitAccess)),
	)
	return nil
}

func isBlobAccessibleForUser(ctx context.Context, blobID int64, user *user_model.User, publicOnly bool) (bool, error) {
	if user.IsAdmin && !publicOnly {
		return true, nil
	}
	ownerVisibilities := []structs.VisibleType{structs.VisibleTypePublic}
	if !user.IsRestricted {
		ownerVisibilities = append(ownerVisibilities, structs.VisibleTypeLimited)
	}

	maxTeamAuthorize := builder.
		Select("max(team.authorize)").
		From("team").
		InnerJoin("team_user", "team_user.team_id = team.id").
		Where(builder.Eq{"team_user.uid": user.ID}.And(builder.Expr("team_user.org_id = `user`.id")))

	maxTeamUnitAccessMode := builder.
		Select("max(team_unit.access_mode)").
		From("team").
		InnerJoin("team_user", "team_user.team_id = team.id").
		InnerJoin("team_unit", "team_unit.team_id = team.id").
		Where(builder.Eq{"team_user.uid": user.ID, "team_unit.type": unit.TypePackages}.And(builder.Expr("team_user.org_id = `user`.id")))

	cond := builder.Eq{"package_blob.id": blobID}.And(
		// owner = user
		builder.Eq{"`user`.id": user.ID}.
			// user can see owner
			Or(builder.In("`user`.visibility", ownerVisibilities)).
			// owner is an organization and user has access to it
			Or(builder.Eq{"`user`.type": user_model.UserTypeOrganization}.
				And(builder.Lte{strconv.Itoa(int(perm.AccessModeRead)): maxTeamAuthorize}.Or(builder.Lte{strconv.Itoa(int(perm.AccessModeRead)): maxTeamUnitAccessMode}))),
	)
	if publicOnly {
		cond = cond.And(builder.Eq{"`user`.visibility": structs.VisibleTypePublic})
	}

	return db.GetEngine(ctx).
		Table("package_blob").
		Join("INNER", "package_file", "package_file.blob_id = package_blob.id").
		Join("INNER", "package_version", "package_version.id = package_file.version_id").
		Join("INNER", "package", "package.id = package_version.package_id").
		Join("INNER", "user", "`user`.id = package.owner_id").
		Where(cond).
		Exist(&PackageBlob{})
}
