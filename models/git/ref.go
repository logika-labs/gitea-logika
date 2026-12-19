// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package git

import (
	"context"
	"fmt"

	module_git "gitea.dev/modules/git"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// IsRefProtected checks whether a branch or tag ref is protected.
func IsRefProtected(ctx context.Context, repoID int64, ref module_git.RefName) (protected bool, err error) {
	ctx, span := tracer.Start(ctx, "ref_protection_check", trace.WithAttributes(
		attribute.Int64("repo_id", repoID),
		attribute.String("ref_name", ref.String()),
	))
	defer func() { endSpan(span, util.Iif(protected, "protected", "unprotected"), err) }()

	if ref.IsBranch() {
		span.SetAttributes(attribute.String("ref_kind", "branch"))
		return IsBranchProtected(ctx, repoID, ref.ShortName())
	}
	if !ref.IsTag() {
		span.SetAttributes(attribute.String("ref_kind", "other"))
		return false, nil
	}
	span.SetAttributes(attribute.String("ref_kind", "tag"), attribute.String("tag_name", ref.ShortName()))

	protectedTags, err := GetProtectedTags(ctx, repoID)
	if err != nil {
		return false, fmt.Errorf("get protected tags: %w", err)
	}
	patterns := make([]string, 0, len(protectedTags))
	for _, protectedTag := range protectedTags {
		patterns = append(patterns, protectedTag.NamePattern)
	}
	span.SetAttributes(attribute.StringSlice("protected_tag_patterns", patterns))
	for _, protectedTag := range protectedTags {
		if err := protectedTag.EnsureCompiledPattern(); err != nil {
			return false, fmt.Errorf("compile protected tag pattern %q: %w", protectedTag.NamePattern, err)
		}
		if protectedTag.matchString(ref.ShortName()) {
			return true, nil
		}
	}

	return false, nil
}
