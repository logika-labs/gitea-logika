// Copyright 2024 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"context"

	"gitea.dev/models/db"
	"gitea.dev/modules/container"
	"gitea.dev/modules/timeutil"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

func init() {
	db.RegisterModel(new(RepoLicense))
}

type RepoLicense struct { //revive:disable-line:exported
	ID          int64 `xorm:"pk autoincr"`
	RepoID      int64 `xorm:"UNIQUE(path) NOT NULL"`
	CommitID    string
	License     string             `xorm:"VARCHAR(255) UNIQUE(path) NOT NULL"`
	LicensePath string             `xorm:"VARCHAR(255) UNIQUE(path) NOT NULL DEFAULT 'LICENSE'"`
	CreatedUnix timeutil.TimeStamp `xorm:"INDEX CREATED"`
	UpdatedUnix timeutil.TimeStamp `xorm:"INDEX UPDATED"`
}

// RepoLicenseList defines a list of repo licenses
type RepoLicenseList []*RepoLicense //revive:disable-line:exported

func (rll RepoLicenseList) StringList() []string {
	var licenses []string
	for _, rl := range rll {
		licenses = append(licenses, rl.License)
	}
	return licenses
}

type DetectedLicense struct {
	// SPDXID of the license
	SPDXID string
	// LicensePath is in repo path to the license
	LicensePath string
}

// GetRepoLicenses returns the license statistics for a repository
func GetRepoLicenses(ctx context.Context, repo *Repository) (RepoLicenseList, error) {
	licenses := make(RepoLicenseList, 0)
	if err := db.GetEngine(ctx).Where("`repo_id` = ?", repo.ID).Asc("`license`").Find(&licenses); err != nil {
		return nil, err
	}
	return licenses, nil
}

func GetUniqueRepoLicenses(ctx context.Context, repo *Repository) (RepoLicenseList, error) {
	licenses := make(RepoLicenseList, 0)
	if err := db.GetEngine(ctx).Select("MAX(`id`) AS `id`, `license`, MAX(`license_path`) AS `license_path`, MAX(`commit_id`) AS `commit_id`").
		Where("`repo_id` = ?", repo.ID).
		GroupBy("`license`").
		Find(&licenses); err != nil {
		return nil, err
	}
	return licenses, nil
}

// UpdateRepoLicenses updates the license statistics for repository
func startLicenseRowsWrite(ctx context.Context, op string, repoID int64) (context.Context, trace.Span) {
	return tracer.Start(ctx, "repo_license_rows_write", trace.WithAttributes(
		attribute.Int64("repo_id", repoID),
		attribute.String("license_op", op),
		attribute.Int64("license_rows_before", countSQL(ctx, "SELECT COUNT(*) FROM `repo_license` WHERE repo_id = ?", repoID)),
	))
}

func endLicenseRowsWrite(ctx context.Context, span trace.Span, repoID int64, commitID, outcome string, err error) {
	if err == nil {
		span.SetAttributes(attribute.Int64("license_rows_after", countSQL(ctx, "SELECT COUNT(*) FROM `repo_license` WHERE repo_id = ?", repoID)))
		if commitID != "" {
			span.SetAttributes(attribute.Int64("license_rows_stale_after", countSQL(ctx, "SELECT COUNT(*) FROM `repo_license` WHERE repo_id = ? AND commit_id <> ?", repoID, commitID)))
		}
	}
	endSpan(span, outcome, err)
}

func UpdateRepoLicenses(ctx context.Context, repo *Repository, commitID string, licenses []DetectedLicense) (err error) {
	ctx, span := startLicenseRowsWrite(ctx, "update", repo.ID)
	distinct := make(container.Set[string], len(licenses))
	for _, l := range licenses {
		distinct.Add(l.SPDXID)
	}
	span.SetAttributes(attribute.String("commit_sha", commitID), attribute.Int("licenses_requested", len(licenses)), attribute.Int("licenses_requested_distinct", len(distinct)))
	outcome := "failed"
	defer func() { endLicenseRowsWrite(ctx, span, repo.ID, commitID, outcome, err) }()
	oldLicenses, err := GetRepoLicenses(ctx, repo)
	if err != nil {
		return err
	}
	for _, license := range licenses {
		upd := false
		for _, o := range oldLicenses {
			// Update already existing license
			if o.License == license.SPDXID {
				o.CommitID = commitID
				o.LicensePath = license.LicensePath
				if _, err := db.GetEngine(ctx).ID(o.ID).Cols("`commit_id`", "`license_path`").Update(o); err != nil {
					return err
				}
				upd = true
				break
			}
		}
		// Insert new license
		if !upd {
			if err := db.Insert(ctx, &RepoLicense{
				RepoID:      repo.ID,
				CommitID:    commitID,
				License:     license.SPDXID,
				LicensePath: license.LicensePath,
			}); err != nil {
				return err
			}
		}
	}
	// Delete old licenses
	licenseToDelete := make([]int64, 0, len(oldLicenses))
	for _, o := range oldLicenses {
		if o.CommitID != commitID {
			licenseToDelete = append(licenseToDelete, o.ID)
		}
	}
	if len(licenseToDelete) > 0 {
		if _, err := db.GetEngine(ctx).In("`id`", licenseToDelete).Delete(&RepoLicense{}); err != nil {
			return err
		}
	}
	outcome = "done"
	return nil
}

// CopyLicense Copy originalRepo license information to destRepo (use for forked repo)
func CopyLicense(ctx context.Context, originalRepo, destRepo *Repository) (err error) {
	ctx, span := startLicenseRowsWrite(ctx, "copy", destRepo.ID)
	span.SetAttributes(attribute.Int64("source_repo_id", originalRepo.ID))
	outcome := "failed"
	defer func() { endLicenseRowsWrite(ctx, span, destRepo.ID, "", outcome, err) }()
	repoLicenses, err := GetRepoLicenses(ctx, originalRepo)
	if err != nil {
		return err
	}
	span.SetAttributes(attribute.Int("licenses_requested", len(repoLicenses)))
	if len(repoLicenses) > 0 {
		newRepoLicenses := make(RepoLicenseList, 0, len(repoLicenses))

		for _, rl := range repoLicenses {
			newRepoLicense := &RepoLicense{
				RepoID:      destRepo.ID,
				CommitID:    rl.CommitID,
				License:     rl.License,
				LicensePath: rl.LicensePath,
			}
			newRepoLicenses = append(newRepoLicenses, newRepoLicense)
		}
		if err = db.Insert(ctx, &newRepoLicenses); err != nil {
			return err
		}
	}
	outcome = "done"
	return nil
}

// CleanRepoLicenses will remove all license record of the repo
func CleanRepoLicenses(ctx context.Context, repo *Repository) (err error) {
	ctx, span := startLicenseRowsWrite(ctx, "clean", repo.ID)
	outcome := "failed"
	defer func() { endLicenseRowsWrite(ctx, span, repo.ID, "", outcome, err) }()
	if err = db.DeleteBeans(ctx, &RepoLicense{
		RepoID: repo.ID,
	}); err != nil {
		return err
	}
	outcome = "done"
	return nil
}
