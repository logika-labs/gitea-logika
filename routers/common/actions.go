// Copyright 2025 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package common

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"

	actions_model "gitea.dev/models/actions"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/modules/actions"
	"gitea.dev/modules/container"
	"gitea.dev/modules/httplib"
	"gitea.dev/modules/log"
	"gitea.dev/modules/util"
	context_module "gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// endLogsSpan treats a not-found answer as an outcome and anything else as our failure.
func endLogsSpan(span trace.Span, outcome *string, err error) {
	switch {
	case err == nil:
	case errors.Is(err, util.ErrNotExist):
		if *outcome == "" {
			*outcome = "not_found"
		}
	default:
		*outcome = "failed"
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.SetAttributes(attribute.String("outcome", *outcome))
	span.End()
}

func openTaskLogs(ctx context.Context, task *actions_model.ActionTask) (io.ReadSeekCloser, error) {
	reader, err := actions.OpenLogs(ctx, task.LogInStorage, task.LogFilename)
	if errors.Is(err, fs.ErrNotExist) {
		// convert fs err to our own error type so that the API can return a 404 instead of a 500
		return nil, util.NewNotExistErrorf("unable to open task logs: %s", task.LogFilename)
	}
	return reader, err
}

func DownloadActionsRunJobLogsWithID(ctx *context_module.Base, ctxRepo *repo_model.Repository, runID, jobID int64) error {
	job, err := actions_model.GetRunJobByRunAndID(ctx, runID, jobID)
	if err != nil {
		return err
	}
	return DownloadActionsRunJobLogs(ctx, ctxRepo, job)
}

// DownloadActionsRunAllJobLogs assumes the run was already resolved against the requesting repository.
func DownloadActionsRunAllJobLogs(ctx *context_module.Base, run *actions_model.ActionRun) (err error) {
	_, span := tracer.Start(ctx, "actions_run_logs_download", trace.WithAttributes(attribute.Int64("run_id", run.ID), attribute.Int64("repo_id", run.RepoID)))
	outcome := ""
	logsAdded, logsSkipped, logsFailed := 0, 0, 0
	defer func() {
		span.SetAttributes(attribute.Int("run_logs_added", logsAdded), attribute.Int("run_logs_skipped", logsSkipped), attribute.Int("run_logs_failed", logsFailed))
		endLogsSpan(span, &outcome, err)
	}()

	runJobs, err := actions_model.GetLatestAttemptJobsByRun(ctx, run)
	if err != nil {
		return fmt.Errorf("GetLatestAttemptJobsByRun: %w", err)
	}

	taskIDs := container.FilterSlice(runJobs, func(job *actions_model.ActionRunJob) (int64, bool) {
		taskID := job.EffectiveTaskID()
		return taskID, taskID != 0
	})
	tasks, err := actions_model.GetTasksMapByIDs(ctx, taskIDs)
	if err != nil {
		return fmt.Errorf("GetTasksMapByIDs: %w", err)
	}
	span.SetAttributes(attribute.Int("run_jobs_total", len(runJobs)), attribute.Int("run_jobs_with_task", len(taskIDs)), attribute.Int("run_tasks_found", len(tasks)))

	// Delay the headers until the first log opens, afterwards a failure can no longer reach
	// the client, so the remaining entries are best-effort.
	var zipWriter *zip.Writer
	for _, job := range runJobs {
		task := tasks[job.EffectiveTaskID()]
		if task == nil || task.LogExpired {
			logsSkipped++
			continue
		}

		reader, err := openTaskLogs(ctx, task)
		if err != nil {
			logsFailed++
			span.RecordError(err)
			log.Error("Failed to open logs of job %d: %v", job.ID, err)
			continue
		}

		if zipWriter == nil {
			ctx.SetServeHeaders(context_module.ServeHeaderOptions{
				Filename:           util.FileNameJoinFields(util.PathBaseStem(run.WorkflowID), "run", run.ID, "logs", ".zip"),
				ContentType:        "application/zip",
				ContentDisposition: httplib.ContentDispositionAttachment,
			})
			zipWriter = zip.NewWriter(ctx.Resp)
		}

		zipFile, err := zipWriter.Create(util.FileNameJoinFields(util.PathBaseStem(run.WorkflowID), job.Name, task.ID, ".log"))
		if err == nil {
			_, err = io.Copy(zipFile, reader)
		}
		reader.Close()
		if err != nil {
			logsFailed++
			span.RecordError(err)
			log.Error("Failed to add logs of job %d to zip: %v", job.ID, err)
		} else {
			logsAdded++
		}
	}
	if zipWriter == nil {
		return util.NewNotExistErrorf("logs not found")
	}
	if err := zipWriter.Close(); err != nil {
		span.RecordError(err)
		outcome = "served_incomplete"
		log.Error("Failed to finalize logs zip of run %d: %v", run.ID, err)
		return nil
	}
	outcome = util.Iif(logsFailed == 0, "served", "served_incomplete")
	return nil
}

func DownloadActionsRunJobLogs(ctx *context_module.Base, ctxRepo *repo_model.Repository, curJob *actions_model.ActionRunJob) (err error) {
	_, span := tracer.Start(ctx, "actions_job_logs_download", trace.WithAttributes(
		attribute.Int64("repo_id", ctxRepo.ID),
		attribute.Int64("job_id", curJob.ID),
		attribute.Int64("job_repo_id", curJob.RepoID),
	))
	outcome := ""
	defer func() { endLogsSpan(span, &outcome, err) }()

	if curJob.RepoID != ctxRepo.ID {
		outcome = "refused_other_repo"
		return util.NewNotExistErrorf("job not found")
	}

	if err := curJob.LoadRun(ctx); err != nil {
		return fmt.Errorf("LoadRun: %w", err)
	}

	taskID := curJob.EffectiveTaskID()
	span.SetAttributes(attribute.Int64("task_id", taskID))
	if taskID == 0 {
		outcome = "not_started"
		return util.NewNotExistErrorf("job not started")
	}
	task, err := actions_model.GetTaskByID(ctx, taskID)
	if err != nil {
		return fmt.Errorf("GetTaskByID: %w", err)
	}
	span.SetAttributes(attribute.Bool("task_log_expired", task.LogExpired), attribute.Int64("task_log_size", task.LogSize))
	if task.LogExpired {
		outcome = "expired"
		return util.NewNotExistErrorf("logs have been cleaned up")
	}

	reader, err := openTaskLogs(ctx, task)
	if err != nil {
		return err
	}
	defer reader.Close()

	ctx.ServeContent(reader, context_module.ServeHeaderOptions{
		Filename:           util.FileNameJoinFields(util.PathBaseStem(curJob.Run.WorkflowID), curJob.Name, task.ID, ".log"),
		ContentLength:      &task.LogSize,
		ContentType:        "text/plain; charset=utf-8",
		ContentDisposition: httplib.ContentDispositionAttachment,
	})
	outcome = "served"
	return nil
}
