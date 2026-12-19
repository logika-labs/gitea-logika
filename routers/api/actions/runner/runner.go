// Copyright 2022 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package runner

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"uuid"

	runnerv1 "gitea.dev/actionslib/runner/v1"
	"gitea.dev/actionslib/runner/v1/runnerv1connect"
	actions_model "gitea.dev/models/actions"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/actions"
	"gitea.dev/modules/log"
	"gitea.dev/modules/util"
	actions_service "gitea.dev/services/actions"

	"connectrpc.com/connect"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	otelcodes "go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

var tracer = otel.Tracer("gitea.dev/routers/api/actions/runner")

// endRunnerSpan closes a runner RPC's span with its outcome; err fails it unless the outcome is a refusal of the runner's own request.
func endRunnerSpan(span trace.Span, err error, outcome string) {
	if err != nil && !strings.HasPrefix(outcome, "refused") {
		outcome = "failed"
		span.RecordError(err)
		span.SetStatus(otelcodes.Error, err.Error())
	}
	span.SetAttributes(attribute.String("outcome", outcome))
	span.End()
}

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
) (_ *connect.Response[runnerv1.RegisterResponse], err error) {
	ctx, span := tracer.Start(ctx, "runner_register", trace.WithAttributes(
		attribute.Int("registration_token_length", len(req.Msg.Token)),
		attribute.Int("runner_name_length", len(req.Msg.Name)),
		attribute.Int("runner_labels_count", len(req.Msg.Labels)),
		attribute.Bool("runner_ephemeral", req.Msg.Ephemeral),
	))
	outcome := "registered"
	defer func() { endRunnerSpan(span, err, outcome) }()
	if req.Msg.Token == "" || req.Msg.Name == "" {
		outcome = "refused_missing_token_or_name"
		return nil, errors.New("missing runner token, name")
	}

	runnerToken, err := actions_model.GetRunnerToken(ctx, req.Msg.Token)
	if err != nil {
		if !errors.Is(err, util.ErrNotExist) {
			span.RecordError(err)
			span.SetStatus(otelcodes.Error, err.Error())
		}
		outcome = "refused_token_not_found"
		return nil, errors.New("runner registration token not found")
	}
	span.SetAttributes(
		attribute.Int64("runner_token_id", runnerToken.ID),
		attribute.Bool("runner_token_was_active", runnerToken.IsActive),
		attribute.Int64("runner_token_owner_id", runnerToken.OwnerID),
		attribute.Int64("runner_token_repo_id", runnerToken.RepoID),
	)

	if !runnerToken.IsActive {
		outcome = "refused_token_inactive"
		return nil, errors.New("runner registration token has been invalidated, please use the latest one")
	}

	if runnerToken.OwnerID > 0 {
		if _, err := user_model.GetUserByID(ctx, runnerToken.OwnerID); err != nil {
			outcome = util.Iif(errors.Is(err, util.ErrNotExist), "refused_token_owner_gone", "failed")
			if outcome == "failed" {
				span.RecordError(err)
				span.SetStatus(otelcodes.Error, err.Error())
			}
			return nil, errors.New("owner of the token not found")
		}
	}

	if runnerToken.RepoID > 0 {
		if _, err := repo_model.GetRepositoryByID(ctx, runnerToken.RepoID); err != nil {
			outcome = util.Iif(errors.Is(err, util.ErrNotExist), "refused_token_repo_gone", "failed")
			if outcome == "failed" {
				span.RecordError(err)
				span.SetStatus(otelcodes.Error, err.Error())
			}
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
		return nil, fmt.Errorf("can't create new runner: %w", err)
	}
	span.SetAttributes(attribute.Int64("runner_id", runner.ID), attribute.Int64("runner_owner_id", runner.OwnerID), attribute.Int64("runner_repo_id", runner.RepoID))

	// update token status
	runnerToken.IsActive = true
	if err := actions_model.UpdateRunnerToken(ctx, runnerToken, "is_active"); err != nil {
		return nil, fmt.Errorf("can't update runner token status: %w", err)
	}

	res := connect.NewResponse(&runnerv1.RegisterResponse{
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
) (_ *connect.Response[runnerv1.DeclareResponse], err error) {
	runner := GetRunner(ctx)
	ctx, span := tracer.Start(ctx, "runner_declare", trace.WithAttributes(
		attribute.Int64("runner_id", runner.ID),
		attribute.StringSlice("runner_labels_before", runner.AgentLabels),
		attribute.StringSlice("runner_labels_requested", req.Msg.GetLabels()),
		attribute.Bool("runner_cancelling_support_before", runner.HasCancellingSupport),
		attribute.Bool("runner_advertises_cancelling", slices.Contains(req.Msg.GetCapabilities(), runnerCapabilityCancelling)),
	))
	outcome := "declared"
	defer func() { endRunnerSpan(span, err, outcome) }()
	if err := actions_model.UpdateRunner(ctx, runner, applyDeclareRequestToRunner(runner, req.Msg)...); err != nil {
		return nil, status.Errorf(codes.Internal, "update runner: %v", err)
	}
	span.SetAttributes(attribute.StringSlice("runner_labels_after", runner.AgentLabels), attribute.Bool("runner_cancelling_support_after", runner.HasCancellingSupport))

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

	var task *runnerv1.Task
	tasksVersion := req.Msg.TasksVersion // task version from runner
	ctx, span := tracer.Start(ctx, "runner_fetch_task", trace.WithAttributes(
		attribute.Int64("runner_id", runner.ID),
		attribute.Int64("runner_owner_id", runner.OwnerID),
		attribute.Int64("runner_repo_id", runner.RepoID),
		attribute.Int64("tasks_version_requested", tasksVersion),
	))
	outcome := "up_to_date"
	defer func() { endRunnerSpan(span, err, outcome) }()
	latestVersion, err := actions_model.GetTasksVersionByScope(ctx, runner.OwnerID, runner.RepoID)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "query tasks version failed: %v", err)
	} else if latestVersion == 0 {
		if err := actions_model.IncreaseTaskVersion(ctx, runner.OwnerID, runner.RepoID); err != nil {
			return nil, status.Errorf(codes.Internal, "fail to increase task version: %v", err)
		}
		// if we don't increase the value of `latestVersion` here,
		// the response of FetchTask will return tasksVersion as zero.
		// and the runner will treat it as an old version of Gitea.
		latestVersion++
	}
	span.SetAttributes(attribute.Int64("tasks_version_latest", latestVersion))

	if tasksVersion != latestVersion {
		// Re-load runner from DB so task assignment uses current IsDisabled state
		// (avoids race where disable commits while this request still has stale runner).
		freshRunner, err := actions_model.GetRunnerByUUID(ctx, runner.UUID)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "get runner: %v", err)
		}
		span.SetAttributes(attribute.Bool("runner_is_disabled", freshRunner.IsDisabled))
		outcome = "none"
		// if the task version in request is not equal to the version in db,
		// it means there may still be some tasks that haven't been assigned.
		// try to pick a task for the runner that send the request.
		if t, ok, throttled, err := actions_service.TryPickTask(ctx, freshRunner); err != nil {
			log.Error("pick task failed: %v", err)
			return nil, status.Errorf(codes.Internal, "pick task: %v", err)
		} else if throttled {
			// Concurrency limit reached: don't advance the runner's tasks version,
			// so it retries on its next poll instead of sleeping until the next bump.
			latestVersion = tasksVersion
			outcome = "throttled"
			//  A steady stream here means MAX_CONCURRENT_TASK_PICKS is too low for the fleet.
			log.Debug("task pick throttled for runner %q (id %d); it will retry on its next poll", freshRunner.Name, freshRunner.ID)
		} else if ok {
			task = t
			outcome = "assigned"
			span.SetAttributes(attribute.Int64("task_id", t.Id))
		}
	}
	span.SetAttributes(attribute.Int64("tasks_version_returned", latestVersion))
	res := connect.NewResponse(&runnerv1.FetchTaskResponse{
		Task:         task,
		TasksVersion: latestVersion,
	})
	return res, nil
}

// UpdateTask updates the task status.
func (s *Service) UpdateTask(
	ctx context.Context,
	req *connect.Request[runnerv1.UpdateTaskRequest],
) (_ *connect.Response[runnerv1.UpdateTaskResponse], err error) {
	runner := GetRunner(ctx)
	ctx, span := tracer.Start(ctx, "runner_update_task", trace.WithAttributes(
		attribute.Int64("runner_id", runner.ID),
		attribute.Int64("task_id", req.Msg.State.GetId()),
		attribute.String("task_result_reported", req.Msg.State.GetResult().String()),
		attribute.Int("task_outputs_received", len(req.Msg.Outputs)),
	))
	outcome := "updated"
	outputsStored, outputsIgnored, outputsFailed := 0, 0, 0
	defer func() {
		span.SetAttributes(
			attribute.Int("task_outputs_stored", outputsStored),
			attribute.Int("task_outputs_ignored", outputsIgnored),
			attribute.Int("task_outputs_failed", outputsFailed),
		)
		endRunnerSpan(span, err, outcome)
	}()

	task, err := actions_model.UpdateTaskByState(ctx, runner.ID, req.Msg.State)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "update task: %v", err)
	}
	span.SetAttributes(attribute.Int64("task_runner_id", task.RunnerID), attribute.Int64("task_id_updated", task.ID), attribute.String("task_status_after", task.Status.String()))

	for k, v := range req.Msg.Outputs {
		if len(k) > 255 {
			outputsIgnored++
			log.Warn("Ignore the output of task %d because the key is too long: %q", task.ID, k)
			continue
		}
		// The value can be a maximum of 1 MB
		if l := len(v); l > 1024*1024 {
			outputsIgnored++
			log.Warn("Ignore the output %q of task %d because the value is too long: %v", k, task.ID, l)
			continue
		}
		// There's another limitation on GitHub that the total of all outputs in a workflow run can be a maximum of 50 MB.
		// We don't check the total size here because it's not easy to do, and it doesn't really worth it.
		// See https://docs.github.com/en/actions/using-jobs/defining-outputs-for-jobs

		if err := actions_model.InsertTaskOutputIfNotExist(ctx, task.ID, k, v); err != nil {
			outputsFailed++
			span.RecordError(err)
			log.Warn("Failed to insert the output %q of task %d: %v", k, task.ID, err)
			// It's ok not to return errors, the runner will resend the outputs.
		} else {
			outputsStored++
		}
	}
	sentOutputs, findErr := actions_model.FindTaskOutputKeyByTaskID(ctx, task.ID)
	if findErr != nil {
		span.RecordError(findErr)
		log.Warn("Failed to find the sent outputs of task %d: %v", task.ID, findErr)
		// It's not to return errors, it can be handled when the runner resends sent outputs.
	} else {
		span.SetAttributes(attribute.Int("task_outputs_acknowledged", len(sentOutputs)))
	}

	if err := task.LoadJob(ctx); err != nil {
		return nil, status.Errorf(codes.Internal, "load job: %v", err)
	}
	if err := task.Job.LoadAttributes(ctx); err != nil {
		return nil, status.Errorf(codes.Internal, "load run: %v", err)
	}

	actions_service.CreateCommitStatusForRunJobs(ctx, task.Job.Run, task.Job)

	if task.Status.IsDone() {
		actions_service.NotifyWorkflowJobStatusUpdateWithTask(ctx, task.Job, task)
	}

	if req.Msg.State.Result != runnerv1.Result_RESULT_UNSPECIFIED {
		if err := actions_service.EmitJobsIfReadyByRun(task.Job.RunID); err != nil {
			span.RecordError(err)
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
	ctx, span := tracer.Start(ctx, "runner_update_log", trace.WithAttributes(
		attribute.Int64("runner_id", runner.ID),
		attribute.Int64("task_id", req.Msg.TaskId),
		attribute.Int64("log_index_requested", req.Msg.Index),
		attribute.Int("log_rows_received", len(req.Msg.Rows)),
		attribute.Bool("log_no_more", req.Msg.NoMore),
	))
	outcome := "failed"
	logRowsWritten := 0
	defer func() {
		span.SetAttributes(attribute.Int("log_rows_written", logRowsWritten))
		endRunnerSpan(span, err, outcome)
	}()

	res := connect.NewResponse(&runnerv1.UpdateLogResponse{})

	task, err := actions_model.GetTaskByID(ctx, req.Msg.TaskId)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "get task: %v", err)
	}
	span.SetAttributes(
		attribute.Int64("task_runner_id", task.RunnerID),
		attribute.Int64("log_ack_before", task.LogLength),
		attribute.Bool("log_in_storage_before", task.LogInStorage),
	)
	if runner.ID != task.RunnerID {
		outcome = "refused_wrong_runner"
		return nil, status.Errorf(codes.Internal, "invalid runner for task")
	}
	ack := task.LogLength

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
		outcome = "acked_archived"
		res.Msg.AckIndex = ack
		span.SetAttributes(attribute.Int64("log_ack_after", res.Msg.AckIndex))
		return res, nil
	}

	// Bail unless we have new rows or a NoMore to finalize. Even with
	// NoMore, bail when the runner has outrun the server — archiving a
	// log with a gap is worse than asking it to retry.
	if len(rows) == 0 && (!req.Msg.NoMore || req.Msg.Index > ack) {
		outcome = "acked_only"
		res.Msg.AckIndex = ack
		span.SetAttributes(attribute.Int64("log_ack_after", res.Msg.AckIndex))
		return res, nil
	}

	// WriteLogs is called even with no rows: with offset==0 it bootstraps
	// an empty DBFS file so TransferLogs below has something to read when
	// the runner finalizes a task that produced no log output.
	ns, err := actions.WriteLogs(ctx, task.LogFilename, task.LogSize, rows)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "unable to append logs to dbfs file: %v", err)
	}
	task.LogLength += int64(len(rows))
	logRowsWritten = len(rows)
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
			return nil, status.Errorf(codes.Internal, "transfer logs: %v", err)
		}
	}

	if err := actions_model.UpdateTask(ctx, task, "log_indexes", "log_length", "log_size", "log_in_storage"); err != nil {
		return nil, status.Errorf(codes.Internal, "update task: %v", err)
	}
	if remove != nil {
		remove()
	}

	outcome = util.Iif(req.Msg.NoMore, "finalized", "appended")
	span.SetAttributes(attribute.Int64("log_ack_after", res.Msg.AckIndex))
	return res, nil
}
