// Copyright 2024 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package markup_test

import (
	"os"
	"testing"

	"gitea.dev/modules/markup"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/test"
)

func TestMain(m *testing.M) {
	setting.SetupGiteaTestEnv()
	markup.RenderBehaviorForTesting.DisableAdditionalAttributes = true
	markup.RefreshFileNamePatterns()
	shutdown, err := test.StartLogika()
	if err != nil {
		panic(err)
	}
	code := m.Run()
	shutdown()
	os.Exit(code)
}
