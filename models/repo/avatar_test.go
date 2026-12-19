// Copyright 2024 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"testing"

	"gitea.dev/models/unittest"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/test"

	"github.com/stretchr/testify/assert"
)

func TestRepoAvatarLink(t *testing.T) {
	defer test.MockVariableValue(&setting.AppURL, "https://localhost/")()
	defer test.MockVariableValue(&setting.AppSubURL, "")()

	repo := &Repository{ID: 1, Avatar: "avatar.png"}
	link := repo.AvatarLink(t.Context())
	assert.Equal(t, "https://localhost/repo-avatars/avatar.png", link)

	setting.AppURL = "https://localhost/sub-path/"
	setting.AppSubURL = "/sub-path"
	link = repo.AvatarLink(t.Context())
	assert.Equal(t, "https://localhost/sub-path/repo-avatars/avatar.png", link)
}

func TestRepoAvatarRandomFallback(t *testing.T) {
	assert.NoError(t, unittest.PrepareTestDatabase())
	defer test.MockVariableValue(&setting.RepoAvatar.Fallback, "random")()

	repo := unittest.AssertExistsAndLoadBean(t, &Repository{ID: 1})
	repo.Avatar = ""
	assert.Equal(t, setting.AppSubURL+"/repo-avatars/1", repo.RelAvatarLink(t.Context()))
	assert.Equal(t, "1", unittest.AssertExistsAndLoadBean(t, &Repository{ID: 1}).Avatar)
}
