// Copyright 2022 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package actions

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	actions_model "gitea.dev/models/actions"
	"gitea.dev/modules/graceful"
	"gitea.dev/modules/log"
	"gitea.dev/modules/queue"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/util"
	notify_service "gitea.dev/services/notify"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

func initGlobalRunnerToken(ctx context.Context) (err error) {
	// use the same env name as the runner, for consistency
	token := os.Getenv("GITEA_RUNNER_REGISTRATION_TOKEN")
	tokenFile := os.Getenv("GITEA_RUNNER_REGISTRATION_TOKEN_FILE")
	ctx, span := tracer.Start(ctx, "actions_runner_token_init", trace.WithAttributes(
		attribute.Bool("runner_token_env_set", token != ""),
		attribute.Bool("runner_token_file_set", tokenFile != ""),
	))
	outcome := "failed"
	defer func() {
		span.SetAttributes(attribute.Int64("runner_token_length", int64(len(token))))
		finishSpan(span, err, outcome)
	}()
	if token != "" && tokenFile != "" {
		outcome = "refused_both_set"
		return errors.New("both GITEA_RUNNER_REGISTRATION_TOKEN and GITEA_RUNNER_REGISTRATION_TOKEN_FILE are set, only one can be used")
	}
	if tokenFile != "" {
		file, err := os.ReadFile(tokenFile)
		if err != nil {
			return fmt.Errorf("unable to read GITEA_RUNNER_REGISTRATION_TOKEN_FILE: %w", err)
		}
		token = strings.TrimSpace(string(file))
	}
	if token == "" {
		outcome = "skipped_none"
		return nil
	}

	if len(token) < 32 {
		outcome = "refused_too_short"
		return errors.New("GITEA_RUNNER_REGISTRATION_TOKEN must be at least 32 random characters")
	}

	existing, err := actions_model.GetRunnerToken(ctx, token)
	if err != nil && !errors.Is(err, util.ErrNotExist) {
		return fmt.Errorf("unable to check existing token: %w", err)
	}
	if existing != nil {
		outcome = "exists_active"
		if !existing.IsActive {
			outcome = "exists_inactive"
			log.Warn("The token defined by GITEA_RUNNER_REGISTRATION_TOKEN is already invalidated, please use the latest one from web UI")
		}
		return nil
	}
	if _, err = actions_model.NewRunnerTokenWithValue(ctx, 0, 0, token); err != nil {
		return err
	}
	outcome = "created"
	return nil
}

func Init(ctx context.Context) error {
	if !setting.Actions.Enabled {
		return nil
	}

	jobEmitterQueue = queue.CreateUniqueQueue(graceful.GetManager().ShutdownContext(), "actions_ready_job", jobEmitterQueueHandler)
	if jobEmitterQueue == nil {
		return errors.New("unable to create actions_ready_job queue")
	}
	go graceful.GetManager().RunWithCancel(jobEmitterQueue)

	notify_service.RegisterNotifier(NewNotifier())
	return initGlobalRunnerToken(ctx)
}
