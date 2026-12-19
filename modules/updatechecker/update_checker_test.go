// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package updatechecker

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"gitea.dev/models/unittest"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/system"
	"gitea.dev/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	unittest.MainTest(m)
}

func TestGiteaUpdateChecker(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	require.NoError(t, system.Init())
	defer test.MockVariableValue(&setting.AppVer, "1.0.0")()

	feed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"latest":{"version":"1.1.0"}}`))
	}))
	defer feed.Close()

	require.NoError(t, GiteaUpdateChecker(feed.URL))
	assert.Equal(t, "1.1.0", GetRemoteVersion(t.Context()))
	assert.True(t, GetNeedUpdate(t.Context()))
}
