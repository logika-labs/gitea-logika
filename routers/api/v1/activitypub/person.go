// Copyright 2022 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package activitypub

import (
	"net/http"

	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
)

func NotImplemented(ctx *context.APIContext) {
	span := utils.StartAPISpan(ctx, "api_read", attribute.String("api_operation", "activitypub.NotImplemented"))
	defer span.End()

	http.Error(ctx.Resp, "Not implemented", http.StatusNotImplemented)
}
