// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package container

import (
	"context"
	"time"

	packages_model "gitea.dev/models/packages"
	"gitea.dev/modules/logika"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

func startRuleSpan(ctx context.Context, pcr *packages_model.PackageCleanupRule) (context.Context, trace.Span) {
	return logika.Tracer.Start(ctx, "package_cleanup_rule", trace.WithAttributes(
		attribute.Int64("package_cleanup_rule_id", pcr.ID),
		attribute.Int64("package_owner_id", pcr.OwnerID),
		attribute.String("package_type", string(pcr.Type)),
		attribute.Int("package_cleanup_keep_count", pcr.KeepCount),
		attribute.Int("package_cleanup_remove_days", pcr.RemoveDays),
	))
}

// endRuleSpan closes the rule's span: partial failure (some packages failed while the rest went on) is its own outcome.
func endRuleSpan(span trace.Span, err error, packagesFailed, versionsDeleted int) {
	defer span.End()
	outcome := "completed"
	if err != nil {
		logika.Fail(span, err)
		outcome = "failed"
	} else if packagesFailed > 0 {
		outcome = "completed_with_failures"
	}
	span.SetAttributes(
		attribute.String("outcome", outcome),
		attribute.Int("package_cleanup_packages_failed", packagesFailed),
		attribute.Int("package_cleanup_versions_deleted", versionsDeleted),
	)
}

// recordVersionDeletion emits the decision to delete one version with every input it was judged on.
func recordVersionDeletion(ctx context.Context, pcr *packages_model.PackageCleanupRule, p *packages_model.Package, pv *packages_model.PackageVersion, rank int, now time.Time, toMatch string, err error) {
	keepMatched := pcr.KeepPatternMatcher != nil && pcr.KeepPatternMatcher.MatchString(toMatch)
	removeSet := pcr.RemovePatternMatcher != nil
	removeMatched := removeSet && pcr.RemovePatternMatcher.MatchString(toMatch)
	outcome := "deleted"
	if err != nil {
		outcome = "failed"
	}
	_, span := logika.Tracer.Start(ctx, "package_cleanup_version", trace.WithAttributes(
		attribute.Int64("package_cleanup_rule_id", pcr.ID),
		attribute.Int64("package_id", p.ID),
		attribute.Int64("package_version_id", pv.ID),
		attribute.Int("package_cleanup_keep_count", pcr.KeepCount),
		attribute.Int("package_version_rank", rank),
		attribute.Int("package_cleanup_remove_days", pcr.RemoveDays),
		attribute.Float64("package_version_age_hours", now.Sub(pv.CreatedUnix.AsLocalTime()).Hours()),
		attribute.Bool("package_cleanup_keep_pattern_matched", keepMatched),
		attribute.Bool("package_cleanup_remove_pattern_set", removeSet),
		attribute.Bool("package_cleanup_remove_pattern_matched", removeMatched),
		attribute.String("outcome", outcome),
	))
	logika.Fail(span, err)
	span.End()
}
