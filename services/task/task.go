// Copyright 2019 Gitea. All rights reserved.
// SPDX-License-Identifier: MIT

package task

import (
	"context"
	"errors"
	"fmt"
	"strings"

	admin_model "gitea.dev/models/admin"
	"gitea.dev/models/db"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/graceful"
	"gitea.dev/modules/json"
	"gitea.dev/modules/log"
	base "gitea.dev/modules/migration"
	"gitea.dev/modules/queue"
	"gitea.dev/modules/secret"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/structs"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"
	repo_service "gitea.dev/services/repository"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/services/task")

func endTaskSpan(span trace.Span, outcome string, err error) {
	span.SetAttributes(attribute.String("outcome", outcome))
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.End()
}

// taskQueue is a global queue of tasks
var taskQueue *queue.WorkerPoolQueue[*admin_model.Task]

// Run a task
func Run(ctx context.Context, t *admin_model.Task) error {
	switch t.Type {
	case structs.TaskTypeMigrateRepo:
		return runMigrateTask(ctx, t)
	default:
		return fmt.Errorf("Unknown task type: %d", t.Type)
	}
}

// Init will start the service to get all unfinished tasks and run them
func Init() error {
	taskQueue = queue.CreateSimpleQueue(graceful.GetManager().ShutdownContext(), "task", handler)
	if taskQueue == nil {
		return errors.New("unable to create task queue")
	}
	go graceful.GetManager().RunWithCancel(taskQueue)
	return nil
}

func handler(items ...*admin_model.Task) []*admin_model.Task {
	for _, task := range items {
		ctx, span := tracer.Start(graceful.GetManager().ShutdownContext(), "task_run", trace.WithNewRoot(), trace.WithAttributes(
			attribute.Int64("migrate_task_id", task.ID),
			attribute.Int64("migrate_task_type", int64(task.Type)),
			attribute.Int64("repo_id", task.RepoID),
			attribute.Int64("owner_id", task.OwnerID),
			attribute.Int64("actor_id", task.DoerID),
			attribute.Int64("migrate_task_status_before", int64(task.Status)),
			attribute.String("outcome", "failed"),
		))
		if err := Run(ctx, task); err != nil {
			log.Error("Run task failed: %v", err)
			if task.Type != structs.TaskTypeMigrateRepo {
				span.RecordError(err)
				span.SetStatus(codes.Error, err.Error())
			}
		}
		span.End()
	}
	return nil
}

// MigrateRepository add migration repository to task
func MigrateRepository(ctx context.Context, doer, u *user_model.User, opts base.MigrateOptions) (err error) {
	ctx, span := tracer.Start(ctx, "task_migrate_create", trace.WithAttributes(
		attribute.Int64("actor_id", doer.ID),
		attribute.Int64("owner_id", u.ID),
		attribute.String("migrate_service", opts.GitServiceType.Name()),
		attribute.Bool("migrate_private_requested", opts.Private),
		attribute.Bool("migrate_force_private", setting.Repository.ForcePrivate),
		attribute.Bool("migrate_mirror", opts.Mirror),
	))
	outcome := "failed"
	defer func() {
		if strings.HasPrefix(outcome, "refused_") {
			endTaskSpan(span, outcome, nil)
			return
		}
		endTaskSpan(span, outcome, err)
	}()

	task, err := CreateMigrateTask(ctx, doer, u, opts)
	if err != nil {
		switch {
		case repo_model.IsErrRepoAlreadyExist(err):
			outcome = "refused_exists"
		case repo_model.IsErrReachLimitOfRepo(err):
			outcome = "refused_repo_limit"
			span.SetAttributes(attribute.Int64("migrate_owner_max_repos", int64(u.MaxCreationLimit())), attribute.Int64("migrate_owner_num_repos", int64(u.NumRepos)))
		case db.IsErrNameReserved(err) || db.IsErrNamePatternNotAllowed(err) || db.IsErrNameCharsNotAllowed(err):
			outcome = "refused_name"
		}
		return err
	}
	span.SetAttributes(attribute.Int64("migrate_task_id", task.ID), attribute.Int64("repo_id", task.RepoID))
	if err = taskQueue.Push(task); err != nil {
		return err
	}
	outcome = "queued"
	return nil
}

// CreateMigrateTask creates a migrate task
func CreateMigrateTask(ctx context.Context, doer, u *user_model.User, opts base.MigrateOptions) (*admin_model.Task, error) {
	// encrypt credentials for persistence
	var err error
	opts.CloneAddrEncrypted, err = secret.EncryptSecret(setting.SecretKey, opts.CloneAddr)
	if err != nil {
		return nil, err
	}
	opts.CloneAddr = util.SanitizeCredentialURLs(opts.CloneAddr)
	opts.AuthPasswordEncrypted, err = secret.EncryptSecret(setting.SecretKey, opts.AuthPassword)
	if err != nil {
		return nil, err
	}
	opts.AuthPassword = ""
	opts.AuthTokenEncrypted, err = secret.EncryptSecret(setting.SecretKey, opts.AuthToken)
	if err != nil {
		return nil, err
	}
	opts.AuthToken = ""
	opts.AWSSecretAccessKeyEncrypted, err = secret.EncryptSecret(setting.SecretKey, opts.AWSSecretAccessKey)
	if err != nil {
		return nil, err
	}
	opts.AWSSecretAccessKey = ""
	bs, err := json.Marshal(&opts)
	if err != nil {
		return nil, err
	}

	trace.SpanFromContext(ctx).SetAttributes(
		attribute.Bool("migrate_clone_addr_has_credentials", util.SanitizeCredentialURLs(opts.CloneAddr) != opts.CloneAddr),
		attribute.Int64("migrate_plain_secrets_left", countPlainSecrets(&opts)),
	)
	task := &admin_model.Task{
		DoerID:         doer.ID,
		OwnerID:        u.ID,
		Type:           structs.TaskTypeMigrateRepo,
		Status:         structs.TaskStatusQueued,
		PayloadContent: string(bs),
	}

	if err := admin_model.CreateTask(ctx, task); err != nil {
		return nil, err
	}

	repo, err := repo_service.CreateRepositoryDirectly(ctx, doer, u, repo_service.CreateRepoOptions{
		Name:           opts.RepoName,
		Description:    opts.Description,
		OriginalURL:    opts.OriginalURL,
		GitServiceType: opts.GitServiceType,
		IsPrivate:      opts.Private || setting.Repository.ForcePrivate,
		IsMirror:       opts.Mirror,
	}, false)
	if err != nil {
		task.EndTime = timeutil.TimeStampNow()
		task.Status = structs.TaskStatusFailed
		err2 := task.UpdateCols(ctx, "end_time", "status")
		if err2 != nil {
			log.Error("UpdateCols Failed: %v", err2.Error())
		}
		return nil, err
	}

	trace.SpanFromContext(ctx).SetAttributes(attribute.Bool("repo_is_private", repo.IsPrivate), attribute.Bool("repo_is_mirror", repo.IsMirror), attribute.Int64("repo_status", int64(repo.Status)))
	task.RepoID = repo.ID
	if err = task.UpdateCols(ctx, "repo_id"); err != nil {
		return nil, err
	}

	return task, nil
}

// RetryMigrateTask retry a migrate task
func RetryMigrateTask(ctx context.Context, repoID int64) (err error) {
	_, span := tracer.Start(ctx, "task_migrate_retry", trace.WithAttributes(attribute.Int64("repo_id", repoID)))
	outcome := "failed"
	defer func() { endTaskSpan(span, outcome, err) }()
	migratingTask, err := admin_model.GetMigratingTask(ctx, repoID)
	if err != nil {
		log.Error("GetMigratingTask: %v", err)
		return err
	}
	span.SetAttributes(attribute.Int64("migrate_task_id", migratingTask.ID), attribute.Int64("migrate_task_status_before", int64(migratingTask.Status)))
	if migratingTask.Status == structs.TaskStatusQueued || migratingTask.Status == structs.TaskStatusRunning {
		outcome = "skipped_active"
		return nil
	}

	// TODO Need to removing the storage/database garbage brought by the failed task

	// Reset task status and messages
	migratingTask.Status = structs.TaskStatusQueued
	migratingTask.Message = ""
	if err = migratingTask.UpdateCols(ctx, "status", "message"); err != nil {
		log.Error("task.UpdateCols failed: %v", err)
		return err
	}

	if err = taskQueue.Push(migratingTask); err != nil {
		return err
	}
	outcome = "requeued"
	return nil
}

// countPlainSecrets counts the credentials still in clear text in options about to be stored
func countPlainSecrets(opts *base.MigrateOptions) (n int64) {
	for _, v := range []string{opts.AuthPassword, opts.AuthToken, opts.AWSSecretAccessKey} {
		if v != "" {
			n++
		}
	}
	if util.SanitizeCredentialURLs(opts.CloneAddr) != opts.CloneAddr {
		n++
	}
	return n
}
