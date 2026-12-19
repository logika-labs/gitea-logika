// Copyright 2023 The Gitea Authors.
// SPDX-License-Identifier: MIT

package admin

import (
	"archive/zip"
	"fmt"
	"runtime/pprof"
	"time"

	"gitea.dev/modules/httplib"
	"gitea.dev/modules/tailmsg"
	"gitea.dev/modules/util"
	"gitea.dev/routers/web/webop"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
)

func MonitorDiagnosis(ctx *context.Context) {
	seconds := min(max(ctx.FormInt64("seconds"), 1), 300)
	op := webop.StartWebOp(ctx, "web_admin_diagnosis",
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin),
		attribute.String("diagnosis_seconds_requested", ctx.FormString("seconds")),
		attribute.Int64("diagnosis_seconds", seconds),
	)
	defer op.End()

	httplib.ServeSetHeaders(ctx.Resp, httplib.ServeHeaderOptions{
		ContentType:        "application/zip",
		Filename:           fmt.Sprintf("gitea-diagnosis-%s.zip", time.Now().Format("20060102-150405")),
		ContentDisposition: httplib.ContentDispositionAttachment,
	})

	zipWriter := zip.NewWriter(ctx.Resp)
	defer zipWriter.Close()

	f, err := zipWriter.CreateHeader(&zip.FileHeader{Name: "goroutine-before.txt", Method: zip.Deflate, Modified: time.Now()})
	if err != nil {
		op.Fail(err)
		ctx.ServerError("Failed to create zip file", err)
		return
	}
	_ = pprof.Lookup("goroutine").WriteTo(f, 1)

	f, err = zipWriter.CreateHeader(&zip.FileHeader{Name: "cpu-profile.dat", Method: zip.Deflate, Modified: time.Now()})
	if err != nil {
		op.Fail(err)
		ctx.ServerError("Failed to create zip file", err)
		return
	}

	err = pprof.StartCPUProfile(f)
	if err == nil {
		time.Sleep(time.Duration(seconds) * time.Second)
		pprof.StopCPUProfile()
		op.Outcome("done")
	} else {
		// another profile is running (a concurrent download): the report goes out without the CPU profile
		op.Error(err)
		op.Outcome("done_without_cpu_profile")
		_, _ = f.Write([]byte(err.Error()))
	}

	f, err = zipWriter.CreateHeader(&zip.FileHeader{Name: "goroutine-after.txt", Method: zip.Deflate, Modified: time.Now()})
	if err != nil {
		op.Fail(err)
		ctx.ServerError("Failed to create zip file", err)
		return
	}
	_ = pprof.Lookup("goroutine").WriteTo(f, 1)

	f, err = zipWriter.CreateHeader(&zip.FileHeader{Name: "heap.dat", Method: zip.Deflate, Modified: time.Now()})
	if err != nil {
		op.Fail(err)
		ctx.ServerError("Failed to create zip file", err)
		return
	}
	_ = pprof.Lookup("heap").WriteTo(f, 0)

	f, err = zipWriter.CreateHeader(&zip.FileHeader{Name: "perftrace.txt", Method: zip.Deflate, Modified: time.Now()})
	if err != nil {
		op.Fail(err)
		ctx.ServerError("Failed to create zip file", err)
		return
	}
	for _, record := range tailmsg.GetManager().GetTraceRecorder().GetRecords() {
		_, _ = f.Write(util.UnsafeStringToBytes(record.Time.Format(time.RFC3339)))
		_, _ = f.Write([]byte(" "))
		_, _ = f.Write(util.UnsafeStringToBytes(record.Content))
		_, _ = f.Write([]byte("\n\n"))
	}
}
