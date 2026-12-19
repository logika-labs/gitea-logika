// Copyright 2014 The Gogs Authors. All rights reserved.
// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package admin

import (
	"net/http"
	"strconv"

	"gitea.dev/models/db"
	system_model "gitea.dev/models/system"
	"gitea.dev/modules/log"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/templates"
	"gitea.dev/routers/web/webop"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
)

const (
	tplNotices templates.TplName = "admin/notice"
)

// Notices show notices for admin
func Notices(ctx *context.Context) {
	ctx.Data["Title"] = ctx.Tr("admin.notices")
	ctx.Data["PageIsAdminNotices"] = true

	total := system_model.CountNotices(ctx)
	page := max(ctx.FormInt("page"), 1)

	notices, err := system_model.Notices(ctx, page, setting.UI.Admin.NoticePagingNum)
	if err != nil {
		ctx.ServerError("Notices", err)
		return
	}
	ctx.Data["Notices"] = notices

	ctx.Data["Total"] = total

	ctx.Data["Page"] = context.NewPagerBuilder(ctx).TotalCount(total).PerPageLimit(setting.UI.Admin.NoticePagingNum).CurPage(page).Build()

	ctx.HTML(http.StatusOK, tplNotices)
}

// DeleteNotices delete the specific notices
func DeleteNotices(ctx *context.Context) {
	op := webop.StartWebOp(ctx, "web_admin_write",
		attribute.String("admin_action", "delete_notices"),
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin),
	)
	defer op.End()
	strs := ctx.FormStrings("ids[]")
	ids := make([]int64, 0, len(strs))
	for i := range strs {
		id, _ := strconv.ParseInt(strs[i], 10, 64)
		if id > 0 {
			ids = append(ids, id)
		}
	}

	op.SetWebAttrs(attribute.Int64("notices_requested", int64(len(strs))), attribute.Int64("notices_valid_ids", int64(len(ids))))
	if err := db.DeleteByIDs[system_model.Notice](ctx, ids...); err != nil {
		op.Fail(err)
		ctx.Flash.Error("DeleteNoticesByIDs: " + err.Error())
		ctx.Status(http.StatusInternalServerError)
	} else {
		op.Outcome("done")
		ctx.Flash.Success(ctx.Tr("admin.notices.delete_success"))
		ctx.Status(http.StatusOK)
	}
}

// EmptyNotices delete all the notices
func EmptyNotices(ctx *context.Context) {
	op := webop.StartWebOp(ctx, "web_admin_write",
		attribute.String("admin_action", "empty_notices"),
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin),
	)
	defer op.End()
	if err := system_model.DeleteNotices(ctx, 0, 0); err != nil {
		op.Fail(err)
		ctx.ServerError("DeleteNotices", err)
		return
	}

	log.Trace("System notices deleted by admin (%s): [start: %d]", ctx.Doer.Name, 0)
	op.SetWebAttrs(attribute.Int64("notices_left", system_model.CountNotices(ctx)))
	op.Outcome("done")
	ctx.Flash.Success(ctx.Tr("admin.notices.delete_success"))
	ctx.Redirect(setting.AppSubURL + "/-/admin/notices")
}
