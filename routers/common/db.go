// Copyright 2021 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package common

import (
	"context"
	"errors"
	"time"

	"gitea.dev/modelmigration"
	"gitea.dev/models/db"
	system_model "gitea.dev/models/system"
	"gitea.dev/modules/log"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/setting/config"
	"gitea.dev/services/versioned_migration"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// InitDBEngine In case of problems connecting to DB, retry connection. Eg, PGSQL in Docker Container on Synology
func InitDBEngine(ctx context.Context) (err error) {
	ctx, span := tracer.Start(ctx, "db_engine_init", trace.WithAttributes(
		attribute.String("db_type", string(setting.Database.Type)),
		attribute.Int("db_connect_retries", setting.Database.DBConnectRetries),
		attribute.Bool("db_auto_migration", setting.Database.AutoMigration),
	))
	attempts, outcome := 0, "ready"
	defer func() {
		if err != nil && outcome == "ready" {
			outcome = "failed"
		}
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.SetAttributes(attribute.Int("db_connect_attempts", attempts), attribute.String("outcome", outcome))
		span.End()
	}()
	log.Info("Beginning ORM engine initialization.")
	for i := 0; i < setting.Database.DBConnectRetries; i++ {
		select {
		case <-ctx.Done():
			outcome = "aborted"
			return errors.New("Aborted due to shutdown:\nin retry ORM engine initialization")
		default:
		}
		attempts++
		log.Info("ORM engine initialization attempt #%d/%d...", i+1, setting.Database.DBConnectRetries)
		if err = db.InitEngineWithMigration(ctx, migrateWithSetting); err == nil {
			break
		} else if i == setting.Database.DBConnectRetries-1 {
			return err
		}
		span.RecordError(err)
		log.Error("ORM engine initialization attempt #%d/%d failed. Error: %v", i+1, setting.Database.DBConnectRetries, err)
		log.Info("Backing off for %d seconds", int64(setting.Database.DBConnectBackoff/time.Second))
		time.Sleep(setting.Database.DBConnectBackoff)
	}
	if attempts == 0 {
		outcome = "no_attempts"
	}
	config.SetDynGetter(system_model.NewDatabaseDynKeyGetter())
	return nil
}

func migrateWithSetting(ctx context.Context, x db.EngineMigration) error {
	span := trace.SpanFromContext(ctx)
	if setting.Database.AutoMigration {
		span.SetAttributes(attribute.String("db_migration_path", "auto"))
		return versioned_migration.Migrate(ctx, x)
	}

	if current, err := modelmigration.GetCurrentDBVersion(x); err != nil {
		return err
	} else if current < 0 {
		span.SetAttributes(attribute.String("db_migration_path", "uninitialized"), attribute.Int64("db_version_found", current))
		// execute migrations when the database isn't initialized even if AutoMigration is false
		return versioned_migration.Migrate(ctx, x)
	} else if expected := modelmigration.ExpectedDBVersion(); current != expected {
		span.SetAttributes(attribute.String("db_migration_path", "mismatch"), attribute.Int64("db_version_found", current), attribute.Int64("db_version_expected", expected), attribute.String("outcome", "refused_version_mismatch"))
		span.End() // log.Fatal below exits before the deferred end
		log.Fatal(`"database.AUTO_MIGRATION" is disabled, but current database version %d is not equal to the expected version %d.`+
			`You can set "database.AUTO_MIGRATION" to true or migrate manually by running "gitea [--config /path/to/app.ini] migrate"`, current, expected)
	} else {
		span.SetAttributes(attribute.String("db_migration_path", "checked"), attribute.Int64("db_version_found", current), attribute.Int64("db_version_expected", expected))
	}
	return nil
}
