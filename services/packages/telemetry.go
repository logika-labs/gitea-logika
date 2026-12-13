// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package packages

import (
	"context"
	"errors"

	packages_model "gitea.dev/models/packages"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/logika"
	"gitea.dev/modules/optional"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

func doerID(doer *user_model.User) int64 {
	if doer == nil {
		return 0
	}
	return doer.ID
}

// startUpload opens the package_upload span for a file being added; outcome and what was stored are set when it ends.
func startUpload(ctx context.Context, pvi *PackageInfo, pfci *PackageFileCreationInfo) (context.Context, trace.Span) {
	return logika.Tracer.Start(ctx, "package_upload", trace.WithAttributes(
		attribute.Int64("package_owner_id", pvi.Owner.ID),
		attribute.String("package_type", string(pvi.PackageType)),
		attribute.String("package_name", pvi.Name),
		attribute.String("package_version", pvi.Version),
		attribute.Int64("package_doer_id", doerID(pfci.Creator)),
		attribute.String("package_file_name", pfci.Filename),
		attribute.Int64("package_upload_bytes", pfci.Data.Size()),
		attribute.Bool("package_overwrite_existing", pfci.OverwriteExisting),
	))
}

// endUpload closes the span with the outcome; for a stored file it re-reads the blob so the size stored is the database's.
func endUpload(ctx context.Context, span trace.Span, pf *packages_model.PackageFile, err error) {
	defer span.End()
	outcome := "stored"
	switch {
	case err == nil:
		span.SetAttributes(attribute.Int64("package_file_id", pf.ID))
		if pb, errBlob := packages_model.GetBlobByID(ctx, pf.BlobID); errBlob != nil {
			logika.Fail(span, errBlob)
			outcome = "failed"
		} else {
			span.SetAttributes(attribute.Int64("package_blob_bytes_stored", pb.Size))
		}
	case errors.Is(err, packages_model.ErrDuplicatePackageVersion):
		outcome = "refused_duplicate_version"
	case errors.Is(err, packages_model.ErrDuplicatePackageFile):
		outcome = "refused_duplicate_file"
	case errors.Is(err, ErrQuotaTotalCount):
		outcome = "refused_quota_count"
	case errors.Is(err, ErrQuotaTypeSize):
		outcome = "refused_quota_type_size"
	case errors.Is(err, ErrQuotaTotalSize):
		outcome = "refused_quota_total_size"
	case errors.Is(err, packages_model.ErrPackageNotExist):
		outcome = "refused_package_missing"
	default:
		outcome = "failed"
		logika.Fail(span, err)
	}
	span.SetAttributes(attribute.String("outcome", outcome))
}

// recordQuota emits one quota comparison: the limit, what the owner already holds and what this upload adds.
func recordQuota(ctx context.Context, kind string, doer, owner *user_model.User, limit, used, requested int64, outcome string, err error) {
	_, span := logika.Tracer.Start(ctx, "package_quota_check", trace.WithAttributes(
		attribute.String("package_quota_kind", kind),
		attribute.Int64("package_owner_id", owner.ID),
		attribute.Int64("package_doer_id", doerID(doer)),
		attribute.Bool("package_doer_is_admin", doer != nil && doer.IsAdmin),
		attribute.Int64("package_quota_limit", limit),
		attribute.Int64("package_quota_used", used),
		attribute.Int64("package_quota_requested", requested),
		attribute.String("outcome", outcome),
	))
	logika.Fail(span, err)
	span.End()
}

// quotaOutcome is the outcome of comparing used+requested to a limit where -1 is unlimited.
func quotaOutcome(limit, used, requested int64) string {
	switch {
	case limit < 0:
		return "unlimited"
	case used+requested > limit:
		return "exceeded"
	}
	return "within"
}

// startRemove opens the package_remove span; scope is what is being deleted (version or package).
func startRemove(ctx context.Context, scope string, doer *user_model.User, packageID, versionID int64) (context.Context, trace.Span) {
	return logika.Tracer.Start(ctx, "package_remove", trace.WithAttributes(
		attribute.String("package_remove_scope", scope),
		attribute.Int64("package_doer_id", doerID(doer)),
		attribute.Int64("package_id", packageID),
		attribute.Int64("package_version_id", versionID),
	))
}

// endRemove closes a version removal; leftover is whether files still reference the version, read back from the database.
func endRemove(ctx context.Context, span trace.Span, err error, hasFiles func(context.Context, int64) (bool, error), versionID int64) {
	defer span.End()
	if err != nil {
		logika.Fail(span, err)
		span.SetAttributes(attribute.String("outcome", "failed"))
		return
	}
	leftover := int64(0)
	has, errHas := hasFiles(ctx, versionID)
	if errHas != nil {
		logika.Fail(span, errHas)
	} else if has {
		leftover = 1
	}
	span.SetAttributes(attribute.String("outcome", "removed"), attribute.Int64("package_remove_leftover", leftover))
}

// endRemovePackage closes a whole-package removal; leftover is the versions still in the database for it.
func endRemovePackage(ctx context.Context, span trace.Span, err error, packageID int64) {
	defer span.End()
	if err != nil {
		logika.Fail(span, err)
		span.SetAttributes(attribute.String("outcome", "failed"))
		return
	}
	left, errCount := packages_model.CountVersions(ctx, &packages_model.PackageSearchOptions{PackageID: packageID, IsInternal: optional.None[bool]()})
	if errCount != nil {
		logika.Fail(span, errCount)
	}
	span.SetAttributes(attribute.String("outcome", "removed"), attribute.Int64("package_remove_leftover", left))
}

// startDownload opens the package_download span for a package file being served.
func startDownload(ctx context.Context, pf *packages_model.PackageFile, pb *packages_model.PackageBlob, method string) (context.Context, trace.Span) {
	return logika.Tracer.Start(ctx, "package_download", trace.WithAttributes(
		attribute.Int64("package_file_id", pf.ID),
		attribute.Int64("package_version_id", pf.VersionID),
		attribute.Bool("package_file_is_lead", pf.IsLead),
		attribute.String("package_download_method", method),
		attribute.Int64("package_blob_id", pb.ID),
	))
}
