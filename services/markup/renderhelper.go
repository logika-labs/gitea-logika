// Copyright 2022 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package markup

import (
	"context"
	"errors"

	"gitea.dev/models/user"
	"gitea.dev/modules/markup"
	"gitea.dev/modules/util"
	gitea_context "gitea.dev/services/context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/services/markup")

// endRenderSpan ends a render helper's span; refusals and not-found links are not errors of Gitea's.
func endRenderSpan(span trace.Span, outcome *string, err error) {
	if *outcome == "" {
		switch {
		case err == nil:
			*outcome = "rendered"
		case errors.Is(err, util.ErrPermissionDenied):
			*outcome = "refused_no_access"
		case errors.Is(err, util.ErrNotExist):
			*outcome = "refused_not_found"
		default:
			*outcome = "failed"
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
	}
	span.SetAttributes(attribute.String("outcome", *outcome))
	span.End()
}

func FormalRenderHelperFuncs() *markup.RenderHelperFuncs {
	return &markup.RenderHelperFuncs{
		RenderRepoFileCodePreview: renderRepoFileCodePreview,
		RenderRepoIssueIconTitle:  renderRepoIssueIconTitle,
		IsUsernameMentionable: func(ctx context.Context, username string) bool {
			mentionedUser, err := user.GetUserByName(ctx, username)
			if err != nil {
				return false
			}

			giteaCtx := gitea_context.GetWebContext(ctx)
			if giteaCtx == nil {
				// when using general context, use user's visibility to check
				return mentionedUser.Visibility.IsPublic()
			}

			// when using gitea context (web context), use user's visibility and user's permission to check
			return user.IsUserVisibleToViewer(giteaCtx, mentionedUser, giteaCtx.Doer)
		},
	}
}

func actorID(doer *user.User) int64 {
	if doer == nil {
		return 0
	}
	return doer.ID
}
