// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package runner

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"gitea.dev/actionslib/pkg/protocol"
	runnerv1 "gitea.dev/actionslib/runner/v1"
	"gitea.dev/actionslib/runner/v1/runnerv1connect"
	"gitea.dev/models/unittest"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newRunnerClient(t *testing.T, uuid, token string) runnerv1connect.RunnerServiceClient {
	path, handler := NewRunnerServiceHandler()
	mux := http.NewServeMux()
	mux.Handle(path, handler)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	withHeaders := connect.WithInterceptors(connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			req.Header().Set(protocol.UUIDHeader, uuid)
			req.Header().Set(protocol.TokenHeader, token)
			return next(ctx, req)
		}
	}))
	return runnerv1connect.NewRunnerServiceClient(server.Client(), server.URL, withHeaders)
}

func TestRunnerServiceLifecycle(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()

	t.Run("Register", func(t *testing.T) {
		anonymous := newRunnerClient(t, "", "")
		_, err := anonymous.Register(ctx, connect.NewRequest(&runnerv1.RegisterRequest{Token: "", Name: "r"}))
		require.Error(t, err)
		_, err = anonymous.Register(ctx, connect.NewRequest(&runnerv1.RegisterRequest{Token: "no-such-token", Name: "r"}))
		require.Error(t, err)
		_, err = anonymous.Register(ctx, connect.NewRequest(&runnerv1.RegisterRequest{Token: "vohJB9QcZuSv1gAXESTk2uqpSjHhsKT9j4zYF84x", Name: "r"}))
		require.Error(t, err, "an inactive token registers nothing")
	})

	anonymous := newRunnerClient(t, "", "")
	res, err := anonymous.Register(ctx, connect.NewRequest(&runnerv1.RegisterRequest{
		Token: "gjItAeJ3CA74hNPmPPo0Zco8I1eMaNcP1jVifjOE", Name: "tracing-runner", Version: "1.0", Labels: []string{"linux"},
	}))
	require.NoError(t, err)
	runner := res.Msg.Runner
	assert.EqualValues(t, 1, len(runner.Labels))

	t.Run("Unregistered", func(t *testing.T) {
		stranger := newRunnerClient(t, "00000000-0000-0000-0000-000000000000", "x")
		_, err := stranger.Declare(ctx, connect.NewRequest(&runnerv1.DeclareRequest{Version: "1.0"}))
		require.Error(t, err)
		wrongToken := newRunnerClient(t, runner.Uuid, "wrong")
		_, err = wrongToken.Declare(ctx, connect.NewRequest(&runnerv1.DeclareRequest{Version: "1.0"}))
		require.Error(t, err)
	})

	client := newRunnerClient(t, runner.Uuid, runner.Token)

	t.Run("Declare and fetch", func(t *testing.T) {
		_, err := client.Declare(ctx, connect.NewRequest(&runnerv1.DeclareRequest{Version: "1.1", Labels: []string{"linux", "docker"}}))
		require.NoError(t, err)
		fetched, err := client.FetchTask(ctx, connect.NewRequest(&runnerv1.FetchTaskRequest{TasksVersion: 0}))
		require.NoError(t, err)
		assert.Nil(t, fetched.Msg.Task)
		again, err := client.FetchTask(ctx, connect.NewRequest(&runnerv1.FetchTaskRequest{TasksVersion: fetched.Msg.TasksVersion}))
		require.NoError(t, err)
		assert.Equal(t, fetched.Msg.TasksVersion, again.Msg.TasksVersion)
	})

	t.Run("Another runner's task", func(t *testing.T) {
		_, err := client.UpdateLog(ctx, connect.NewRequest(&runnerv1.UpdateLogRequest{TaskId: 47, Index: 0}))
		require.Error(t, err)
		_, err = client.UpdateTask(ctx, connect.NewRequest(&runnerv1.UpdateTaskRequest{State: &runnerv1.TaskState{Id: 47}}))
		require.Error(t, err)
	})
}
