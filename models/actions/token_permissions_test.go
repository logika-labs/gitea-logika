// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package actions

import (
	"fmt"
	"testing"

	"gitea.dev/models/db"
	"gitea.dev/models/perm"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unit"
	"gitea.dev/models/unittest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestComputeTaskTokenPermissionsRestrictsForkAndCrossRepository(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 4})
	other := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})

	newTask := func(isFork bool) *ActionTask {
		job := &ActionRunJob{RepoID: repo.ID, OwnerID: repo.OwnerID, RunID: 1, Name: "token-job", JobID: "job", Status: StatusRunning}
		require.NoError(t, db.Insert(ctx, job))
		task := &ActionTask{JobID: job.ID, RepoID: repo.ID, OwnerID: repo.OwnerID, IsForkPullRequest: isFork, TokenHash: fmt.Sprintf("token-permissions-%d", job.ID)}
		require.NoError(t, db.Insert(ctx, task))
		return task
	}

	t.Run("same repository, not a fork", func(t *testing.T) {
		perms, err := ComputeTaskTokenPermissions(ctx, newTask(false), repo)
		require.NoError(t, err)
		assert.NotEmpty(t, perms.UnitAccessModes)
	})

	t.Run("fork pull request", func(t *testing.T) {
		perms, err := ComputeTaskTokenPermissions(ctx, newTask(true), repo)
		require.NoError(t, err)
		for _, mode := range perms.UnitAccessModes {
			assert.LessOrEqual(t, mode, perm.AccessModeRead)
		}
		assert.Equal(t, perm.AccessModeNone, perms.UnitAccessModes[unit.TypeIssues])
	})

	t.Run("another repository", func(t *testing.T) {
		perms, err := ComputeTaskTokenPermissions(ctx, newTask(false), other)
		require.NoError(t, err)
		for _, mode := range perms.UnitAccessModes {
			assert.LessOrEqual(t, mode, perm.AccessModeRead)
		}
	})
}
