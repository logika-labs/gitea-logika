// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package admin

import (
	"net/http"
	"strconv"

	"gitea.dev/modules/queue"
	"gitea.dev/modules/setting"
	"gitea.dev/routers/web/webop"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
)

func Queues(ctx *context.Context) {
	if !setting.IsProd {
		initTestQueueOnce()
	}
	ctx.Data["Title"] = ctx.Tr("admin.monitor.queues")
	ctx.Data["PageIsAdminMonitorQueue"] = true
	ctx.Data["Queues"] = queue.GetManager().ManagedQueues()
	ctx.HTML(http.StatusOK, tplQueue)
}

// QueueManage shows details for a specific queue
func QueueManage(ctx *context.Context) {
	qid := ctx.PathParamInt64("qid")
	mq := queue.GetManager().GetManagedQueue(qid)
	if mq == nil {
		ctx.Status(http.StatusNotFound)
		return
	}
	ctx.Data["Title"] = ctx.Tr("admin.monitor.queue", mq.GetName())
	ctx.Data["PageIsAdminMonitor"] = true
	ctx.Data["Queue"] = mq
	ctx.HTML(http.StatusOK, tplQueueManage)
}

// QueueSet sets the maximum number of workers and other settings for this queue
func QueueSet(ctx *context.Context) {
	op := webop.StartWebOp(ctx, "web_admin_write",
		attribute.String("admin_action", "queue_set"),
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin),
	)
	defer op.End()
	qid := ctx.PathParamInt64("qid")
	op.SetWebAttrs(attribute.Int64("queue_id", qid))
	mq := queue.GetManager().GetManagedQueue(qid)
	if mq == nil {
		op.Outcome("refused_not_found")
		ctx.Status(http.StatusNotFound)
		return
	}

	maxNumberStr := ctx.FormString("max-number")

	var err error
	var maxNumber int
	if len(maxNumberStr) > 0 {
		maxNumber, err = strconv.Atoi(maxNumberStr)
		if err != nil {
			op.Outcome("refused_form_invalid")
			ctx.Flash.Error(ctx.Tr("admin.monitor.queue.settings.maxnumberworkers.error"))
			ctx.Redirect(setting.AppSubURL + "/-/admin/monitor/queue/" + strconv.FormatInt(qid, 10))
			return
		}
		op.SetWebAttrs(attribute.Int64("queue_max_workers_requested", int64(maxNumber)))
		if maxNumber < -1 {
			maxNumber = -1
		}
	} else {
		maxNumber = mq.GetWorkerMaxNumber()
	}

	op.SetWebAttrs(attribute.Int64("queue_max_workers_before", int64(mq.GetWorkerMaxNumber())))
	mq.SetWorkerMaxNumber(maxNumber)
	op.SetWebAttrs(attribute.Int64("queue_max_workers_after", int64(mq.GetWorkerMaxNumber())))
	op.Outcome("done")
	ctx.Flash.Success(ctx.Tr("admin.monitor.queue.settings.changed"))
	ctx.Redirect(setting.AppSubURL + "/-/admin/monitor/queue/" + strconv.FormatInt(qid, 10))
}

func QueueRemoveAllItems(ctx *context.Context) {
	// Gitea's queue doesn't have transaction support
	// So in rare cases, the queue could be corrupted/out-of-sync
	// Site admin could remove all items from the queue to make it work again
	op := webop.StartWebOp(ctx, "web_admin_write",
		attribute.String("admin_action", "queue_remove_all_items"),
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin),
	)
	defer op.End()
	qid := ctx.PathParamInt64("qid")
	op.SetWebAttrs(attribute.Int64("queue_id", qid))
	mq := queue.GetManager().GetManagedQueue(qid)
	if mq == nil {
		op.Outcome("refused_not_found")
		ctx.Status(http.StatusNotFound)
		return
	}

	if err := mq.RemoveAllItems(ctx); err != nil {
		op.Fail(err)
		ctx.ServerError("RemoveAllItems", err)
		return
	}

	op.Outcome("done")
	ctx.Flash.Success(ctx.Tr("admin.monitor.queue.settings.remove_all_items_done"))
	ctx.Redirect(setting.AppSubURL + "/-/admin/monitor/queue/" + strconv.FormatInt(qid, 10))
}
