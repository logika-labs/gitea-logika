// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package middleware

import (
	"os"
	"testing"

	"gitea.dev/modules/test"
)

func TestMain(m *testing.M) {
	shutdown, err := test.StartLogika()
	if err != nil {
		panic(err)
	}
	code := m.Run()
	shutdown()
	os.Exit(code)
}
