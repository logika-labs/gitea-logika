// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repository

import (
	"context"
	"slices"

	actions_model "gitea.dev/models/actions"
	"gitea.dev/models/db"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unit"
	"gitea.dev/modules/log"
	actions_service "gitea.dev/services/actions"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// UpdateRepositoryUnits updates a repository's units
func UpdateRepositoryUnits(ctx context.Context, repo *repo_model.Repository, units []repo_model.RepoUnit, deleteUnitTypes []unit.Type) (err error) {
	disableActions := slices.Contains(deleteUnitTypes, unit.TypeActions)
	ctx, span := tracer.Start(ctx, "repo_units_update", trace.WithAttributes(
		attribute.Int64("repo_id", repo.ID),
		attribute.Int("units_enabled_requested", len(units)),
		attribute.Int("units_disabled_requested", len(deleteUnitTypes)),
		attribute.Bool("actions_disabled", disableActions),
		attribute.Int64("repo_units_before", countRows(ctx, "repo_unit", "repo_id = ?", repo.ID)),
	))
	defer func() {
		if err != nil {
			failSpan(span, err)
		} else {
			span.SetAttributes(
				attribute.Int64("repo_units_after", countRows(ctx, "repo_unit", "repo_id = ?", repo.ID)),
				attribute.Int64("disabled_units_left", countDisabledUnitsLeft(ctx, repo.ID, deleteUnitTypes, units)),
			)
		}
		span.End()
	}()

	err = db.WithTx(ctx, func(ctx context.Context) error {
		// Delete existing settings of units before adding again
		for _, u := range units {
			deleteUnitTypes = append(deleteUnitTypes, u.Type)
		}

		for _, u := range units {
			if u.Type == unit.TypeActions {
				if err := actions_model.DeleteScheduleTaskByRepo(ctx, repo.ID); err != nil {
					log.Error("DeleteScheduleTaskByRepo: %v", err)
					failSpan(span, err)
				}
				if err := actions_service.DetectAndHandleSchedules(ctx, repo); err != nil {
					log.Error("DetectAndHandleSchedules: %v", err)
					failSpan(span, err)
				}
				break
			}
		}

		if _, err = db.GetEngine(ctx).Where("repo_id = ?", repo.ID).In("type", deleteUnitTypes).Delete(new(repo_model.RepoUnit)); err != nil {
			return err
		}

		if len(units) > 0 {
			if err = db.Insert(ctx, units); err != nil {
				return err
			}
		}

		return nil
	})
	if err != nil {
		return err
	}

	// only disabling stops in-progress schedule runs
	if disableActions {
		if err := actions_service.CleanRepoScheduleTasks(ctx, repo); err != nil {
			log.Error("CleanRepoScheduleTasks: %v", err)
			failSpan(span, err)
		}
	}
	return nil
}

// countDisabledUnitsLeft counts the rows left of unit types asked to be disabled and not enabled again
func countDisabledUnitsLeft(ctx context.Context, repoID int64, deleted []unit.Type, enabled []repo_model.RepoUnit) int64 {
	var n int64
	for _, t := range deleted {
		if slices.ContainsFunc(enabled, func(u repo_model.RepoUnit) bool { return u.Type == t }) {
			continue
		}
		n += countRows(ctx, "repo_unit", "repo_id = ? AND type = ?", repoID, t)
	}
	return n
}
