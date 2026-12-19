// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repository

import (
	"testing"

	issues_model "gitea.dev/models/issues"
	"gitea.dev/models/unittest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMergeCustomLabels(t *testing.T) {
	files := mergeCustomLabelFiles(optionFileList{
		all:    []string{"a", "a.yaml", "a.yml"},
		custom: nil,
	})
	assert.Equal(t, []string{"a.yaml"}, files, "yaml file should win")

	files = mergeCustomLabelFiles(optionFileList{
		all:    []string{"a", "a.yaml"},
		custom: []string{"a"},
	})
	assert.Equal(t, []string{"a"}, files, "custom file should win")

	files = mergeCustomLabelFiles(optionFileList{
		all:    []string{"a", "a.yml", "a.yaml"},
		custom: []string{"a", "a.yml"},
	})
	assert.Equal(t, []string{"a.yml"}, files, "custom yml file should win if no yaml")
}

func TestInitializeLabels(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	require.NoError(t, LoadRepoConfig())
	before, err := issues_model.CountLabelsByRepoID(t.Context(), 1)
	require.NoError(t, err)
	template, err := LoadTemplateLabelsByDisplayName("Default")
	require.NoError(t, err)

	require.NoError(t, InitializeLabels(t.Context(), 1, "Default", false))
	after, err := issues_model.CountLabelsByRepoID(t.Context(), 1)
	require.NoError(t, err)
	assert.Equal(t, before+int64(len(template)), after)
}
