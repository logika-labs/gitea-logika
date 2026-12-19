// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package policy

import (
	"fmt"
	"os"
	"testing"

	"gitea.dev/modules/test"
)

func TestMain(m *testing.M) {
	os.Exit(func() int {
		shutdownLogika, err := test.StartLogika()
		if err != nil {
			fmt.Fprintf(os.Stderr, "unable to start logika: %v\n", err)
			return 1
		}
		defer shutdownLogika()
		return m.Run()
	}())
}
