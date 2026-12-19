// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package terraform

import (
	"context"

	packages_model "gitea.dev/models/packages"
	"gitea.dev/modules/optional"
	terraform_module "gitea.dev/modules/packages/terraform"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// IsLocked is a helper function to check if the terraform state is locked
func IsLocked(ctx context.Context, pkg *packages_model.Package) (bool, error) {
	// Non terraform state packages aren't handled here
	if pkg.Type == packages_model.TypeTerraformState {
		return false, nil
	}

	lock, err := terraform_module.GetLock(ctx, pkg.ID)
	if err != nil {
		return false, err
	}
	trace.SpanFromContext(ctx).SetAttributes(attribute.Bool("terraform_lock_read", true), attribute.Bool("terraform_state_locked", lock.IsLocked()))
	return lock.IsLocked(), nil
}

// IsLatest is a helper function to check if the terraform state is the latest version
func IsLatest(ctx context.Context, pd *packages_model.PackageDescriptor) (bool, error) {
	if pd.Package.Type == packages_model.TypeTerraformState {
		return false, nil
	}
	latestPvs, _, err := packages_model.SearchLatestVersions(ctx, &packages_model.PackageSearchOptions{
		PackageID:  pd.Package.ID,
		IsInternal: optional.Some(false),
	})
	if err != nil {
		return false, err
	}
	isLatest := len(latestPvs) > 0 && latestPvs[0].ID == pd.Version.ID
	trace.SpanFromContext(ctx).SetAttributes(attribute.Bool("terraform_latest_read", true), attribute.Bool("terraform_version_is_latest", isLatest))
	return isLatest, nil
}
