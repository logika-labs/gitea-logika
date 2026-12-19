// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"context"

	"gitea.dev/models/db"
	"gitea.dev/modules/log"
	"gitea.dev/modules/setting"

	"github.com/urfave/cli/v3"
	"go.opentelemetry.io/otel/attribute"
)

func newDoctorConvertCommand() *cli.Command {
	return &cli.Command{
		Name:        "convert",
		Usage:       "Convert the database",
		Description: "A command to convert an existing MySQL database from utf8 to utf8mb4 or MSSQL database from varchar to nvarchar",
		Action:      runDoctorConvert,
	}
}

func runDoctorConvert(ctx context.Context, cmd *cli.Command) (err error) {
	ctx, span := tracer.Start(ctx, "doctor_convert")
	var outcome string
	defer func() { endSpan(span, outcome, err) }()
	if err := initDB(ctx); err != nil {
		return err
	}
	span.SetAttributes(attribute.String("db_type", string(setting.Database.Type)))

	log.Info("AppPath: %s", setting.AppPath)
	log.Info("AppWorkPath: %s", setting.AppWorkPath)
	log.Info("Custom path: %s", setting.CustomPath)
	log.Info("Log path: %s", setting.Log.RootPath)
	log.Info("Configuration file: %s", setting.CustomConf)

	switch {
	case setting.Database.Type.IsMySQL():
		if err := db.ConvertDatabaseTable(); err != nil {
			endSpan(span, "", err)
			log.Fatal("Failed to convert database & table: %v", err)
			return err
		}
		cprintln(cmd, "Converted successfully, please confirm your database's character set is now utf8mb4")
	case setting.Database.Type.IsMSSQL():
		if err := db.ConvertVarcharToNVarchar(); err != nil {
			endSpan(span, "", err)
			log.Fatal("Failed to convert database from varchar to nvarchar: %v", err)
			return err
		}
		cprintln(cmd, "Converted successfully, please confirm your database's all columns character is NVARCHAR now")
	default:
		cprintln(cmd, "This command can only be used with a MySQL or MSSQL database")
		outcome = "skipped_unsupported_db"
	}

	return nil
}
