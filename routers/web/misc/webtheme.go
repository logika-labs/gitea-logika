// Copyright 2025 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package misc

import (
	"net/http"
	"slices"

	user_model "gitea.dev/models/user"
	"gitea.dev/modules/optional"
	"gitea.dev/modules/templates"
	"gitea.dev/modules/util"
	"gitea.dev/modules/web/middleware"
	"gitea.dev/routers/web/webop"
	"gitea.dev/services/context"
	user_service "gitea.dev/services/user"
	"gitea.dev/services/webtheme"

	"go.opentelemetry.io/otel/attribute"
)

func WebThemeList(ctx *context.Context) {
	curWebTheme := ctx.TemplateContext.CurrentWebTheme()
	renderUtils := templates.NewRenderUtils(ctx)
	allThemes := webtheme.GetAvailableThemes()

	var results []map[string]any
	for _, theme := range allThemes {
		results = append(results, map[string]any{
			"name":  renderUtils.RenderThemeItem(theme, 14),
			"value": theme.InternalName,
			"class": "item js-aria-clickable" + util.Iif(theme.InternalName == curWebTheme.InternalName, " selected", ""),
		})
	}
	ctx.JSON(http.StatusOK, map[string]any{"results": results})
}

func WebThemeApply(ctx *context.Context) {
	themeName := ctx.FormString("theme")
	available := slices.ContainsFunc(webtheme.GetAvailableThemes(), func(t *webtheme.ThemeMetaInfo) bool { return t.InternalName == themeName })
	op := webop.StartWebOp(ctx, "web_theme_apply",
		attribute.Bool("is_signed_in", ctx.Doer != nil),
		attribute.String("theme_requested", themeName),
		attribute.Bool("theme_requested_available", available),
	)
	defer op.End()
	if ctx.Doer != nil {
		op.SetWebAttrs(attribute.Int64("actor_id", ctx.Doer.ID))
		opts := &user_service.UpdateOptions{Theme: optional.Some(themeName)}
		if err := user_service.UpdateUser(ctx, ctx.Doer, opts); err != nil {
			op.Fail(err) // the page still answers 200: the choice is simply not kept
			return
		}
		if stored, err := user_model.GetUserByID(ctx, ctx.Doer.ID); err != nil {
			op.Error(err)
		} else {
			op.SetWebAttrs(attribute.String("theme_after", stored.Theme))
		}
		op.Outcome("saved_for_user")
	} else {
		middleware.SetSiteCookie(ctx.Resp, middleware.CookieTheme, themeName, 0)
		op.Outcome("saved_in_cookie")
	}
}
