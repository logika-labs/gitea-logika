// Copyright 2018 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"context"

	"gitea.dev/models/db"
	"gitea.dev/modules/log"
	"gitea.dev/modules/setting"
	"gitea.dev/services/versioned_migration"

	"github.com/urfave/cli/v3"
	"go.opentelemetry.io/otel/trace"
)

func newMigrateCommand() *cli.Command {
	return &cli.Command{
		Name:        "migrate",
		Usage:       "Migrate the database",
		Description: `This is a command for migrating the database, so that you can run "gitea admin create user" before starting the server.`,
		Action:      withCommandSpan(runMigrate),
	}
}

func runMigrate(ctx context.Context, c *cli.Command) error {
	if err := initDB(ctx); err != nil {
		return err
	}

	log.Info("AppPath: %s", setting.AppPath)
	log.Info("AppWorkPath: %s", setting.AppWorkPath)
	log.Info("Custom path: %s", setting.CustomPath)
	log.Info("Log path: %s", setting.Log.RootPath)
	log.Info("Configuration file: %s", setting.CustomConf)

	// not cancelled by a signal, as before, but still traced under this command
	span := trace.SpanFromContext(ctx)
	if err := db.InitEngineWithMigration(trace.ContextWithSpan(context.Background(), span), versioned_migration.Migrate); err != nil {
		endSpan(span, "", err)
		log.Fatal("Failed to initialize ORM engine: %v", err)
		return err
	}

	return nil
}
