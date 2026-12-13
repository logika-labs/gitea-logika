// Copyright 2022 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package runner

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"uuid"

	runnerv1 "gitea.dev/actionslib/runner/v1"
	"gitea.dev/actionslib/runner/v1/runnerv1connect"
	actions_model "gitea.dev/models/actions"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/actions"
	"gitea.dev/modules/log"
	"gitea.dev/modules/logika"
	"gitea.dev/modules/util"
	actions_service "gitea.dev/services/actions"

	"connectrpc.com/connect"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func NewRunnerServiceHandler() (string, http.Handler) {
	return runnerv1connect.NewRunnerServiceHandler(
		&Service{},
		connect.WithCompressMinBytes(1024),
		withRunner,
	)
}

var _ runnerv1connect.RunnerServiceClient = (*Service)(nil)

type Service struct{}

// Register for new runner.
func (s *Service) Register(
	ctx context.Context,
	req *connect.Request[runnerv1.RegisterRequest],
) (res *connect.Response[runnerv1.RegisterResponse], err error) {
	ctx, span := logika.Tracer.Start(ctx, "actions_runner_register", trace.WithAttributes(
		attribute.Int("actions_runner_name_length", len(req.Msg.Name)),
		attribute.Int("actions_runner_label_count", len(req.Msg.Labels)),
		attribute.Bool("actions_runner_ephemeral", req.Msg.Ephemeral),
		attribute.Bool("actions_runner_token_given", req.Msg.Token != ""),
	))
	outcome := "registered"
	var tokenFound, tokenActive bool
	var tokenOwnerID, tokenRepoID int64
	defer func() {
		span.SetAttributes(
			attribute.String("outcome", outcome),
			attribute.Bool("actions_runner_token_found", tokenFound),
			attribute.Bool("actions_runner_token_active", tokenActive),
			attribute.Int64("actions_runner_token_owner_id", tokenOwnerID),
			attribute.Int64("actions_runner_token_repo_id", tokenRepoID),
		)
		span.End()
	}()

	if req.Msg.Token == "" || req.Msg.Name == "" {
		outcome = "refused_missing_fields"
		return nil, errors.New("missing runner token, name")
	}

	runnerToken, err := actions_model.GetRunnerToken(ctx, req.Msg.Token)
	if err != nil {
		if !errors.Is(err, util.ErrNotExist) {
			outcome = "failed_token_lookup"
			logika.Fail(span, err)
			return nil, errors.New("runner registration token not found")
		}
		outcome = "refused_token_unknown"
		return nil, errors.New("runner registration token not found")
	}
	tokenFound, tokenActive = true, runnerToken.IsActive
	tokenOwnerID, tokenRepoID = runnerToken.OwnerID, runnerToken.RepoID

	if !runnerToken.IsActive {
		outcome = "refused_token_inactive"
		return nil, errors.New("runner registration token has been invalidated, please use the latest one")
	}

	if runnerToken.OwnerID > 0 {
		if _, err := user_model.GetUserByID(ctx, runnerToken.OwnerID); err != nil {
			outcome = "refused_owner_missing"
			return nil, errors.New("owner of the token not found")
		}
	}

	if runnerToken.RepoID > 0 {
		if _, err := repo_model.GetRepositoryByID(ctx, runnerToken.RepoID); err != nil {
			outcome = "refused_repo_missing"
			return nil, errors.New("repository of the token not found")
		}
	}

	labels := req.Msg.Labels
	hasCancellingSupport := slices.Contains(req.Msg.GetCapabilities(), runnerCapabilityCancelling)

	// create new runner
	name := util.EllipsisDisplayString(req.Msg.Name, 255)
	runner := &actions_model.ActionRunner{
		UUID:                 uuid.New().String(),
		Name:                 name,
		OwnerID:              runnerToken.OwnerID,
		RepoID:               runnerToken.RepoID,
		Version:              req.Msg.Version,
		AgentLabels:          labels,
		Ephemeral:            req.Msg.Ephemeral,
		HasCancellingSupport: hasCancellingSupport,
	}
	runner.GenerateAndFillToken()

	// create new runner
	if err := actions_model.CreateRunner(ctx, runner); err != nil {
		outcome = "failed_create_runner"
		logika.Fail(span, err)
		return nil, errors.New("can't create new runner")
	}
	span.SetAttributes(
		attribute.Int64("actions_runner_id", runner.ID),
		attribute.Int64("actions_runner_owner_id", runner.OwnerID),
		attribute.Int64("actions_runner_repo_id", runner.RepoID),
		attribute.Int("actions_runner_label_count_stored", len(runner.AgentLabels)),
	)

	// update token status
	runnerToken.IsActive = true
	if err := actions_model.UpdateRunnerToken(ctx, runnerToken, "is_active"); err != nil {
		outcome = "failed_update_token"
		logika.Fail(span, err)
		return nil, errors.New("can't update runner token status")
	}

	res = connect.NewResponse(&runnerv1.RegisterResponse{
		Runner: &runnerv1.Runner{
			Id:        runner.ID,
			Uuid:      runner.UUID,
			Token:     runner.Token,
			Name:      runner.Name,
			Version:   runner.Version,
			Labels:    runner.AgentLabels,
			Ephemeral: runner.Ephemeral,
		},
	})

	return res, nil
}

// runnerCapabilityCancelling is the wire string the runner advertises in its
// capabilities list to indicate it understands the transitional cancelling
// state and will run post-step cleanup before finalizing the task.
const runnerCapabilityCancelling = "cancelling"

type declareRequest interface {
	proto.Message
	GetVersion() string
	GetLabels() []string
	GetCapabilities() []string
}

func applyDeclareRequestToRunner(runner *actions_model.ActionRunner, req declareRequest) []string {
	runner.AgentLabels = req.GetLabels()
	runner.Version = req.GetVersion()

	cols := []string{"agent_labels", "version"}
	hasCancellingSupport := slices.Contains(req.GetCapabilities(), runnerCapabilityCancelling)
	if runner.HasCancellingSupport != hasCancellingSupport {
		runner.HasCancellingSupport = hasCancellingSupport
		cols = append(cols, "has_cancelling_support")
	}

	return cols
}

func (s *Service) Declare(
	ctx context.Context,
	req *connect.Request[runnerv1.DeclareRequest],
) (*connect.Response[runnerv1.DeclareResponse], error) {
	runner := GetRunner(ctx)
	ctx, span := logika.Tracer.Start(ctx, "actions_runner_declare", trace.WithAttributes(
		attribute.Int64("actions_runner_id", runner.ID),
		attribute.Int("actions_runner_label_count", len(req.Msg.Labels)),
	))
	defer span.End()
	if err := actions_model.UpdateRunner(ctx, runner, applyDeclareRequestToRunner(runner, req.Msg)...); err != nil {
		span.SetAttributes(attribute.String("outcome", "failed_update"))
		logika.Fail(span, err)
		return nil, status.Errorf(codes.Internal, "update runner: %v", err)
	}
	span.SetAttributes(attribute.String("outcome", "declared"), attribute.Int("actions_runner_label_count_stored", len(runner.AgentLabels)))

	resp := connect.NewResponse(&runnerv1.DeclareResponse{
		Runner: &runnerv1.Runner{
			Id:      runner.ID,
			Uuid:    runner.UUID,
			Token:   runner.Token,
			Name:    runner.Name,
			Version: runner.Version,
			Labels:  runner.AgentLabels,
		},
	})
	// Capabilities are communicated via headers to avoid a hard dependency on a proto bump.
	// Older runners ignore unknown headers; newer runners can use this for feature negotiation.
	resp.Header().Set("X-Gitea-Actions-Capabilities", actions_model.RunnerCapabilities())
	return resp, nil
}

// FetchTask assigns a task to the runner
func (s *Service) FetchTask(
	ctx context.Context,
	req *connect.Request[runnerv1.FetchTaskRequest],
) (_ *connect.Response[runnerv1.FetchTaskResponse], err error) {
	runner := GetRunner(ctx)
	ctx, span := logika.Tracer.Start(ctx, "actions_task_fetch", trace.WithAttributes(
		attribute.Int64("actions_runner_id", runner.ID),
		attribute.Int64("actions_tasks_version_requested", req.Msg.TasksVersion),
	))
	outcome := "up_to_date"
	var latestVersion, returnedVersion int64
	var taskID int64
	defer func() {
		span.SetAttributes(
			attribute.String("outcome", outcome),
			attribute.Int64("actions_tasks_version_latest", latestVersion),
			attribute.Int64("actions_tasks_version_returned", returnedVersion),
			attribute.Int64("actions_task_id", taskID),
		)
		logika.Fail(span, err)
		span.End()
	}()

	var task *runnerv1.Task
	tasksVersion := req.Msg.TasksVersion // task version from runner
	latestVersion, err = actions_model.GetTasksVersionByScope(ctx, runner.OwnerID, runner.RepoID)
	if err != nil {
		outcome = "failed"
		return nil, status.Errorf(codes.Internal, "query tasks version failed: %v", err)
	} else if latestVersion == 0 {
		if err = actions_model.IncreaseTaskVersion(ctx, runner.OwnerID, runner.RepoID); err != nil {
			outcome = "failed"
			return nil, status.Errorf(codes.Internal, "fail to increase task version: %v", err)
		}
		// if we don't increase the value of `latestVersion` here,
		// the response of FetchTask will return tasksVersion as zero.
		// and the runner will treat it as an old version of Gitea.
		latestVersion++
	}
	returnedVersion = latestVersion

	if tasksVersion != latestVersion {
		outcome = "none_waiting"
		// Re-load runner from DB so task assignment uses current IsDisabled state
		// (avoids race where disable commits while this request still has stale runner).
		freshRunner, err := actions_model.GetRunnerByUUID(ctx, runner.UUID)
		if err != nil {
			outcome = "failed"
			return nil, status.Errorf(codes.Internal, "get runner: %v", err)
		}
		// if the task version in request is not equal to the version in db,
		// it means there may still be some tasks that haven't been assigned.
		// try to pick a task for the runner that send the request.
		if t, ok, throttled, err := actions_service.TryPickTask(ctx, freshRunner); err != nil {
			outcome = "failed"
			log.Error("pick task failed: %v", err)
			return nil, status.Errorf(codes.Internal, "pick task: %v", err)
		} else if throttled {
			outcome = "throttled"
			// Concurrency limit reached: don't advance the runner's tasks version,
			// so it retries on its next poll instead of sleeping until the next bump.
			returnedVersion = tasksVersion
			//  A steady stream here means MAX_CONCURRENT_TASK_PICKS is too low for the fleet.
			log.Debug("task pick throttled for runner %q (id %d); it will retry on its next poll", freshRunner.Name, freshRunner.ID)
		} else if ok {
			outcome = "assigned"
			task = t
			taskID = t.Id
		}
	}
	res := connect.NewResponse(&runnerv1.FetchTaskResponse{
		Task:         task,
		TasksVersion: returnedVersion,
	})
	return res, nil
}

// UpdateTask updates the task status.
func (s *Service) UpdateTask(
	ctx context.Context,
	req *connect.Request[runnerv1.UpdateTaskRequest],
) (_ *connect.Response[runnerv1.UpdateTaskResponse], err error) {
	runner := GetRunner(ctx)
	ctx, span := logika.Tracer.Start(ctx, "actions_task_update", trace.WithAttributes(
		attribute.Int64("actions_runner_id", runner.ID),
		attribute.Int64("actions_task_id", req.Msg.State.GetId()),
		attribute.String("actions_task_result_reported", req.Msg.State.GetResult().String()),
		attribute.Int("actions_task_outputs_received", len(req.Msg.Outputs)),
	))
	outcome := "updated"
	var outputsKeyTooLong, outputsValueTooLarge, outputsInsertFailed, outputsSent int
	var sentLookupFailed bool
	defer func() {
		span.SetAttributes(
			attribute.String("outcome", outcome),
			attribute.Int("actions_task_outputs_key_too_long", outputsKeyTooLong),
			attribute.Int("actions_task_outputs_value_too_large", outputsValueTooLarge),
			attribute.Int("actions_task_outputs_insert_failed", outputsInsertFailed),
			attribute.Int("actions_task_outputs_stored", outputsSent),
			attribute.Bool("actions_task_outputs_lookup_failed", sentLookupFailed),
		)
		if outcome != "refused_wrong_runner" {
			logika.Fail(span, err)
		}
		span.End()
	}()

	task, err := actions_model.UpdateTaskByState(ctx, runner.ID, req.Msg.State)
	if err != nil {
		outcome = "failed"
		if errors.Is(err, util.ErrPermissionDenied) {
			outcome = "refused_wrong_runner"
		}
		return nil, status.Errorf(codes.Internal, "update task: %v", err)
	}
	span.SetAttributes(
		attribute.Int64("actions_task_runner_id", task.RunnerID),
		attribute.Int64("actions_job_id", task.JobID),
		attribute.String("actions_task_status", task.Status.String()),
		attribute.Bool("actions_task_done", task.Status.IsDone()),
	)

	for k, v := range req.Msg.Outputs {
		if len(k) > 255 {
			outputsKeyTooLong++
			log.Warn("Ignore the output of task %d because the key is too long: %q", task.ID, k)
			continue
		}
		// The value can be a maximum of 1 MB
		if l := len(v); l > 1024*1024 {
			outputsValueTooLarge++
			log.Warn("Ignore the output %q of task %d because the value is too long: %v", k, task.ID, l)
			continue
		}
		// There's another limitation on GitHub that the total of all outputs in a workflow run can be a maximum of 50 MB.
		// We don't check the total size here because it's not easy to do, and it doesn't really worth it.
		// See https://docs.github.com/en/actions/using-jobs/defining-outputs-for-jobs

		if err := actions_model.InsertTaskOutputIfNotExist(ctx, task.ID, k, v); err != nil {
			outputsInsertFailed++
			slog.ErrorContext(ctx, "actions: task output not stored", "task_id", task.ID, "error", err)
			log.Warn("Failed to insert the output %q of task %d: %v", k, task.ID, err)
			// It's ok not to return errors, the runner will resend the outputs.
		}
	}
	sentOutputs, err := actions_model.FindTaskOutputKeyByTaskID(ctx, task.ID)
	if err != nil {
		sentLookupFailed = true
		slog.ErrorContext(ctx, "actions: stored task outputs not read", "task_id", task.ID, "error", err)
		log.Warn("Failed to find the sent outputs of task %d: %v", task.ID, err)
		// It's not to return errors, it can be handled when the runner resends sent outputs.
	}
	outputsSent = len(sentOutputs)

	if err := task.LoadJob(ctx); err != nil {
		outcome = "failed"
		return nil, status.Errorf(codes.Internal, "load job: %v", err)
	}
	if err := task.Job.LoadAttributes(ctx); err != nil {
		outcome = "failed"
		return nil, status.Errorf(codes.Internal, "load run: %v", err)
	}

	actions_service.CreateCommitStatusForRunJobs(ctx, task.Job.Run, task.Job)

	if task.Status.IsDone() {
		actions_service.NotifyWorkflowJobStatusUpdateWithTask(ctx, task.Job, task)
	}

	if req.Msg.State.Result != runnerv1.Result_RESULT_UNSPECIFIED {
		if err := actions_service.EmitJobsIfReadyByRun(task.Job.RunID); err != nil {
			slog.ErrorContext(ctx, "actions: ready jobs not emitted", "run_id", task.Job.RunID, "error", err)
			log.Error("Emit ready jobs of run %d: %v", task.Job.RunID, err)
		}
		if task.Job.Run.Status.IsDone() {
			actions_service.NotifyWorkflowRunStatusUpdateWithReload(ctx, task.Job.RepoID, task.Job.RunID)
		}
	}

	return connect.NewResponse(&runnerv1.UpdateTaskResponse{
		State: &runnerv1.TaskState{
			Id:     req.Msg.State.Id,
			Result: task.Status.AsResult(),
		},
		SentOutputs: sentOutputs,
	}), nil
}

// UpdateLog uploads log of the task.
func (s *Service) UpdateLog(
	ctx context.Context,
	req *connect.Request[runnerv1.UpdateLogRequest],
) (_ *connect.Response[runnerv1.UpdateLogResponse], err error) {
	runner := GetRunner(ctx)
	ctx, span := logika.Tracer.Start(ctx, "actions_log_append", trace.WithAttributes(
		attribute.Int64("actions_runner_id", runner.ID),
		attribute.Int64("actions_task_id", req.Msg.TaskId),
		attribute.Int64("actions_log_index", req.Msg.Index),
		attribute.Int("actions_log_rows_received", len(req.Msg.Rows)),
		attribute.Bool("actions_log_no_more", req.Msg.NoMore),
	))
	outcome := "appended"
	var taskRunnerID, ackBefore, ackAfter int64
	var rowsAppended int
	defer func() {
		span.SetAttributes(
			attribute.String("outcome", outcome),
			attribute.Int64("actions_task_runner_id", taskRunnerID),
			attribute.Int64("actions_log_ack_before", ackBefore),
			attribute.Int64("actions_log_ack_after", ackAfter),
			attribute.Int("actions_log_rows_appended", rowsAppended),
		)
		if outcome != "refused_wrong_runner" {
			logika.Fail(span, err)
		}
		span.End()
	}()

	res := connect.NewResponse(&runnerv1.UpdateLogResponse{})

	task, err := actions_model.GetTaskByID(ctx, req.Msg.TaskId)
	if err != nil {
		outcome = "failed"
		return nil, status.Errorf(codes.Internal, "get task: %v", err)
	}
	taskRunnerID = task.RunnerID
	if runner.ID != task.RunnerID {
		outcome = "refused_wrong_runner"
		return nil, status.Errorf(codes.Internal, "invalid runner for task")
	}
	ack := task.LogLength
	ackBefore, ackAfter = ack, ack

	// Trim rows the runner already had acked.
	var rows []*runnerv1.LogRow
	if req.Msg.Index <= ack && int64(len(req.Msg.Rows))+req.Msg.Index > ack {
		rows = req.Msg.Rows[ack-req.Msg.Index:]
	}

	// Ack a re-sent finalize idempotently. Appending new rows past the seal errors.
	if task.LogInStorage {
		if len(rows) > 0 {
			outcome = "refused_archived"
			return nil, status.Errorf(codes.AlreadyExists, "log file has been archived")
		}
		outcome = "already_archived"
		res.Msg.AckIndex = ack
		return res, nil
	}

	// Bail unless we have new rows or a NoMore to finalize. Even with
	// NoMore, bail when the runner has outrun the server — archiving a
	// log with a gap is worse than asking it to retry.
	if len(rows) == 0 && (!req.Msg.NoMore || req.Msg.Index > ack) {
		outcome = "nothing_new"
		res.Msg.AckIndex = ack
		return res, nil
	}

	// WriteLogs is called even with no rows: with offset==0 it bootstraps
	// an empty DBFS file so TransferLogs below has something to read when
	// the runner finalizes a task that produced no log output.
	ns, err := actions.WriteLogs(ctx, task.LogFilename, task.LogSize, rows)
	if err != nil {
		outcome = "failed"
		return nil, status.Errorf(codes.Internal, "unable to append logs to dbfs file: %v", err)
	}
	task.LogLength += int64(len(rows))
	rowsAppended = len(rows)
	for _, n := range ns {
		task.LogIndexes = append(task.LogIndexes, task.LogSize)
		task.LogSize += int64(n)
	}

	res.Msg.AckIndex = task.LogLength

	var remove func()
	if req.Msg.NoMore {
		task.LogInStorage = true
		remove, err = actions.TransferLogs(ctx, task.LogFilename)
		if err != nil {
			outcome = "failed"
			return nil, status.Errorf(codes.Internal, "transfer logs: %v", err)
		}
	}

	if err := actions_model.UpdateTask(ctx, task, "log_indexes", "log_length", "log_size", "log_in_storage"); err != nil {
		outcome = "failed"
		return nil, status.Errorf(codes.Internal, "update task: %v", err)
	}
	if remove != nil {
		remove()
	}
	ackAfter = task.LogLength
	if req.Msg.NoMore {
		outcome = "finalized"
	}

	return res, nil
}
