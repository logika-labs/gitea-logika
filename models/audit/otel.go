// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package audit

import "go.opentelemetry.io/otel"

var tracer = otel.Tracer("gitea.dev/models/audit")
