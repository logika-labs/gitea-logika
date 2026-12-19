// Copyright 2022 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package container

import (
	"context"
	"fmt"
	"time"

	"gitea.dev/models/db"
	packages_model "gitea.dev/models/packages"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/log"
	"gitea.dev/modules/optional"
	packages_module "gitea.dev/modules/packages"
	packages_service "gitea.dev/services/packages"
	alpine_service "gitea.dev/services/packages/alpine"
	arch_service "gitea.dev/services/packages/arch"
	cargo_service "gitea.dev/services/packages/cargo"
	container_service "gitea.dev/services/packages/container"
	debian_service "gitea.dev/services/packages/debian"
	rpm_service "gitea.dev/services/packages/rpm"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/services/packages/cleanup")

// ruleStats counts what one cleanup rule decided for the versions it looked at
type ruleStats struct {
	considered, keptByCount, keptContainer, keptPattern, keptRecent, keptNoMatch, removed, removeFailed, removedLatest int
	removedMinAgeHours                                                                                                 int64
	removedMinRank                                                                                                     int
}

// CleanupTask executes cleanup rules and cleanup expired package data
func CleanupTask(ctx context.Context, olderThan time.Duration) error {
	if err := ExecuteCleanupRules(ctx); err != nil {
		return err
	}

	return CleanupExpiredData(ctx, olderThan)
}

func executeCleanupOneRulePackage(ctx context.Context, pcr *packages_model.PackageCleanupRule, p *packages_model.Package, stats *ruleStats) (versionDeleted bool, err error) {
	olderThan := time.Now().AddDate(0, 0, -pcr.RemoveDays)
	pvs, _, err := packages_model.SearchVersions(ctx, &packages_model.PackageSearchOptions{
		PackageID:  p.ID,
		IsInternal: optional.Some(false),
		Sort:       packages_model.SortCreatedDesc,
	})
	if err != nil {
		return false, fmt.Errorf("CleanupRule [%d]: SearchVersions failed: %w", pcr.ID, err)
	}
	stats.considered += len(pvs)
	rankOffset := min(max(pcr.KeepCount, 0), len(pvs))
	stats.keptByCount += rankOffset
	if pcr.KeepCount > 0 {
		if pcr.KeepCount < len(pvs) {
			pvs = pvs[pcr.KeepCount:]
		} else {
			pvs = nil
		}
	}
	for i, pv := range pvs {
		if pcr.Type == packages_model.TypeContainer {
			if skip, err := container_service.ShouldBeSkipped(ctx, pcr, p, pv); err != nil {
				return false, fmt.Errorf("CleanupRule [%d]: container.ShouldBeSkipped failed: %w", pcr.ID, err)
			} else if skip {
				log.Debug("Rule[%d]: keep '%s/%s' (container)", pcr.ID, p.Name, pv.Version)
				stats.keptContainer++
				continue
			}
		}
		toMatch := pv.LowerVersion
		if pcr.MatchFullName {
			toMatch = p.LowerName + "/" + pv.LowerVersion
		}
		if pcr.KeepPatternMatcher != nil && pcr.KeepPatternMatcher.MatchString(toMatch) {
			log.Debug("Rule[%d]: keep '%s/%s' (keep pattern)", pcr.ID, p.Name, pv.Version)
			stats.keptPattern++
			continue
		}
		if pv.CreatedUnix.AsLocalTime().After(olderThan) {
			log.Debug("Rule[%d]: keep '%s/%s' (remove days) %v", pcr.ID, p.Name, pv.Version, pv.CreatedUnix.FormatDate())
			stats.keptRecent++
			continue
		}
		if pcr.RemovePatternMatcher != nil && !pcr.RemovePatternMatcher.MatchString(toMatch) {
			log.Debug("Rule[%d]: keep '%s/%s' (remove pattern)", pcr.ID, p.Name, pv.Version)
			stats.keptNoMatch++
			continue
		}
		log.Debug("Rule[%d]: remove '%s/%s'", pcr.ID, p.Name, pv.Version)
		if err := packages_service.DeletePackageVersionAndReferences(ctx, pv); err != nil {
			log.Error("CleanupRule [%d]: DeletePackageVersionAndReferences failed: %v", pcr.ID, err)
			stats.removeFailed++
			continue
		}
		versionDeleted = true
		ageHours := int64(time.Since(pv.CreatedUnix.AsLocalTime()) / time.Hour)
		if stats.removed == 0 || ageHours < stats.removedMinAgeHours {
			stats.removedMinAgeHours = ageHours
		}
		if stats.removed == 0 || rankOffset+i < stats.removedMinRank {
			stats.removedMinRank = rankOffset + i
		}
		stats.removed++
		if pv.LowerVersion == "latest" {
			stats.removedLatest++
		}
	}
	return versionDeleted, nil
}

func executeCleanupOneRule(ctx context.Context, pcr *packages_model.PackageCleanupRule) (err error) {
	ctx, span := tracer.Start(ctx, "package_cleanup_rule", trace.WithAttributes(
		attribute.Int64("cleanup_rule_id", pcr.ID),
		attribute.Int64("owner_id", pcr.OwnerID),
		attribute.String("package_type", string(pcr.Type)),
		attribute.Int("rule_keep_count", pcr.KeepCount),
		attribute.Int("rule_remove_days", pcr.RemoveDays),
		attribute.Bool("rule_has_keep_pattern", pcr.KeepPattern != ""),
		attribute.Bool("rule_has_remove_pattern", pcr.RemovePattern != ""),
	))
	var stats ruleStats
	packagesFailed := 0
	defer func() {
		span.SetAttributes(
			attribute.Int("package_versions_considered", stats.considered),
			attribute.Int("package_versions_kept_count", stats.keptByCount),
			attribute.Int("package_versions_kept_container", stats.keptContainer),
			attribute.Int("package_versions_kept_pattern", stats.keptPattern),
			attribute.Int("package_versions_kept_recent", stats.keptRecent),
			attribute.Int("package_versions_kept_no_match", stats.keptNoMatch),
			attribute.Int("package_versions_removed", stats.removed),
			attribute.Int("package_versions_remove_failed", stats.removeFailed),
			attribute.Int("package_versions_removed_latest", stats.removedLatest),
			attribute.Int("packages_failed", packagesFailed),
		)
		if stats.removed > 0 {
			span.SetAttributes(attribute.Int64("removed_min_age_hours", stats.removedMinAgeHours), attribute.Int("removed_min_rank", stats.removedMinRank))
		}
		outcome := "done"
		switch {
		case err != nil:
			outcome = "failed"
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		case packagesFailed > 0 || stats.removeFailed > 0:
			outcome = "partial"
			span.SetStatus(codes.Error, "partial")
		}
		span.SetAttributes(attribute.String("outcome", outcome))
		span.End()
	}()

	if err := pcr.CompiledPattern(); err != nil {
		return fmt.Errorf("CleanupRule [%d]: CompilePattern failed: %w", pcr.ID, err)
	}

	packages, err := packages_model.GetPackagesByType(ctx, pcr.OwnerID, pcr.Type)
	if err != nil {
		return fmt.Errorf("CleanupRule [%d]: GetPackagesByType failed: %w", pcr.ID, err)
	}
	span.SetAttributes(attribute.Int("packages_found", len(packages)))

	anyVersionDeleted := false
	for _, p := range packages {
		versionDeleted := false
		err = db.WithTx(ctx, func(ctx context.Context) (err error) {
			versionDeleted, err = executeCleanupOneRulePackage(ctx, pcr, p, &stats)
			return err
		})
		if err != nil {
			log.Error("CleanupRule [%d]: executeCleanupOneRulePackage(%d) failed: %v", pcr.ID, p.ID, err)
			span.RecordError(err)
			packagesFailed++
			continue
		}
		anyVersionDeleted = anyVersionDeleted || versionDeleted
		if versionDeleted {
			if pcr.Type == packages_model.TypeCargo {
				owner, err := user_model.GetUserByID(ctx, pcr.OwnerID)
				if err != nil {
					return fmt.Errorf("GetUserByID failed: %w", err)
				}
				if err := cargo_service.UpdatePackageIndexIfExists(ctx, owner, owner, p.ID); err != nil {
					return fmt.Errorf("CleanupRule [%d]: cargo.UpdatePackageIndexIfExists failed: %w", pcr.ID, err)
				}
			}
		}
	}

	if anyVersionDeleted {
		switch pcr.Type {
		case packages_model.TypeDebian:
			if err := debian_service.BuildAllRepositoryFiles(ctx, pcr.OwnerID); err != nil {
				return fmt.Errorf("CleanupRule [%d]: debian.BuildAllRepositoryFiles failed: %w", pcr.ID, err)
			}
		case packages_model.TypeAlpine:
			if err := alpine_service.BuildAllRepositoryFiles(ctx, pcr.OwnerID); err != nil {
				return fmt.Errorf("CleanupRule [%d]: alpine.BuildAllRepositoryFiles failed: %w", pcr.ID, err)
			}
		case packages_model.TypeRpm:
			if err := rpm_service.BuildAllRepositoryFiles(ctx, pcr.OwnerID); err != nil {
				return fmt.Errorf("CleanupRule [%d]: rpm.BuildAllRepositoryFiles failed: %w", pcr.ID, err)
			}
		case packages_model.TypeArch:
			release, err := arch_service.AcquireRegistryLock(ctx, pcr.OwnerID)
			if err != nil {
				return err
			}
			defer release()

			if err := arch_service.BuildAllRepositoryFiles(ctx, pcr.OwnerID); err != nil {
				return fmt.Errorf("CleanupRule [%d]: arch.BuildAllRepositoryFiles failed: %w", pcr.ID, err)
			}
		}
	}
	return nil
}

func ExecuteCleanupRules(ctx context.Context) error {
	return packages_model.IterateEnabledCleanupRules(ctx, func(ctx context.Context, pcr *packages_model.PackageCleanupRule) error {
		select {
		case <-ctx.Done():
			return db.ErrCancelledf("While processing package cleanup rules")
		default:
		}

		err := executeCleanupOneRule(ctx, pcr)
		if err != nil {
			log.Error("CleanupRule [%d]: executeCleanupOneRule failed: %v", pcr.ID, err)
		}
		return nil
	})
}

func CleanupExpiredData(ctx context.Context, olderThan time.Duration) (err error) {
	ctx, span := tracer.Start(ctx, "package_cleanup_expired", trace.WithAttributes(
		attribute.Int64("older_than_seconds", int64(olderThan/time.Second)),
	))
	packagesDeleted, blobStoreFailed := 0, 0
	defer func() {
		span.SetAttributes(attribute.Int("packages_unreferenced_deleted", packagesDeleted), attribute.Int("blob_store_delete_failed", blobStoreFailed))
		outcome := "done"
		if err != nil {
			outcome = "failed"
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		} else if left, lerr := packages_model.FindExpiredUnreferencedBlobs(ctx, olderThan); lerr == nil {
			span.SetAttributes(attribute.Int("blobs_expired_left", len(left)))
		}
		span.SetAttributes(attribute.String("outcome", outcome))
		span.End()
	}()

	pbs := make([]*packages_model.PackageBlob, 0, 100)
	if err := db.WithTx(ctx, func(ctx context.Context) error {
		if err := container_service.Cleanup(ctx, olderThan); err != nil {
			return err
		}

		ps, err := packages_model.FindUnreferencedPackages(ctx)
		if err != nil {
			return err
		}
		for _, p := range ps {
			if err := packages_model.DeleteAllProperties(ctx, packages_model.PropertyTypePackage, p.ID); err != nil {
				return err
			}
			if err := packages_model.DeletePackageByID(ctx, p.ID); err != nil {
				return err
			}
			packagesDeleted++
		}

		// HINT: PACKAGE-DEFER-STORAGE-DELETE: Handle blob deletion for package storage
		pbs, err = packages_model.FindExpiredUnreferencedBlobs(ctx, olderThan)
		if err != nil {
			return err
		}

		for _, pb := range pbs {
			if err := packages_model.DeleteBlobByID(ctx, pb.ID); err != nil {
				return err
			}
		}
		span.SetAttributes(attribute.Int("blobs_expired_deleted", len(pbs)))
		return nil
	}); err != nil {
		return err
	}

	contentStore := packages_module.NewContentStore()
	for _, pb := range pbs {
		if err := contentStore.Delete(packages_module.BlobHash256Key(pb.HashSHA256)); err != nil {
			log.Error("Error deleting package blob [%v]: %v", pb.ID, err)
			span.RecordError(err)
			blobStoreFailed++
		}
	}

	return nil
}
