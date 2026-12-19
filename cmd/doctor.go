// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"context"
	"errors"
	"fmt"
	golog "log"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"

	"gitea.dev/modelmigration"
	"gitea.dev/modelmigration/base"
	"gitea.dev/models/db"
	"gitea.dev/modules/container"
	"gitea.dev/modules/log"
	"gitea.dev/modules/setting"
	"gitea.dev/services/doctor"

	"github.com/urfave/cli/v3"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

func newDoctorCommand() *cli.Command {
	return &cli.Command{
		Name:        "doctor",
		Usage:       "Diagnose and optionally fix problems, convert or re-create database tables",
		Description: "A command to diagnose problems with the current Gitea instance according to the given configuration. Some problems can optionally be fixed by modifying the database or data storage.",
		Commands: []*cli.Command{
			newDoctorCheckCommand(),
			newRecreateTableCommand(),
			newDoctorConvertCommand(),
		},
	}
}

func newDoctorCheckCommand() *cli.Command {
	return &cli.Command{
		Name:        "check",
		Usage:       "Diagnose and optionally fix problems",
		Description: "A command to diagnose problems with the current Gitea instance according to the given configuration. Some problems can optionally be fixed by modifying the database or data storage.",
		Action:      runDoctorCheck,
		Flags: []cli.Flag{
			&cli.BoolFlag{
				Name:  "list",
				Usage: "List the available checks",
			},
			&cli.BoolFlag{
				Name:  "default",
				Usage: "Run the default checks (if neither --run or --all is set, this is the default behaviour)",
			},
			&cli.StringSliceFlag{
				Name:  "run",
				Usage: "Run the provided checks - (if --default is set, the default checks will also run)",
			},
			&cli.BoolFlag{
				Name:  "all",
				Usage: "Run all the available checks",
			},
			&cli.BoolFlag{
				Name:  "fix",
				Usage: "Automatically fix what we can",
			},
			&cli.StringFlag{
				Name:  "log-file",
				Usage: `Name of the log file (no verbose log output by default). Set to "-" to output to stdout`,
			},
			&cli.BoolFlag{
				Name:    "color",
				Aliases: []string{"H"},
				Usage:   "Use color for outputted information",
			},
		},
	}
}

func newRecreateTableCommand() *cli.Command {
	return &cli.Command{
		Name:      "recreate-table",
		Usage:     "Recreate tables from XORM definitions and copy the data.",
		ArgsUsage: "[TABLE]... : (TABLEs to recreate - leave blank for all)",
		Flags: []cli.Flag{
			&cli.BoolFlag{
				Name:  "debug",
				Usage: "Print SQL commands sent",
			},
		},
		Description: `The database definitions Gitea uses change across versions, sometimes changing default values and leaving old unused columns.

This command will cause Xorm to recreate tables, copying over the data and deleting the old table.

You should back-up your database before doing this and ensure that your database is up-to-date first.`,
		Action: runRecreateTable,
	}
}

func runRecreateTable(ctx context.Context, cmd *cli.Command) (err error) {
	ctx, span := tracer.Start(ctx, "doctor_recreate_table", trace.WithAttributes(attribute.StringSlice("db_tables_requested", cmd.Args().Slice())))
	var swallowed error
	var refusal string
	defer func() {
		if swallowed != nil {
			endSpan(span, "", swallowed)
			return
		}
		if refusal == "" && errors.Is(err, modelmigration.ErrDBNotCurrent) {
			refusal = "refused_db_not_current"
		} else if refusal == "" {
			refusal = refusalOf(err)
		}
		endSpan(span, refusal, err)
	}()
	// Redirect the default golog to here
	golog.SetFlags(0)
	golog.SetPrefix("")
	golog.SetOutput(log.LoggerToWriter(log.GetLogger(log.DEFAULT).Info))

	debug := cmd.Bool("debug")
	setting.MustInstalled()
	setting.LoadDBSetting()

	if debug {
		setting.InitSQLLoggersForCli(log.DEBUG)
	} else {
		setting.InitSQLLoggersForCli(log.INFO)
	}

	setting.Database.LogSQL = debug
	if err := db.InitEngine(ctx); err != nil {
		cprintln(cmd, err)
		cprintln(cmd, "Check if you are using the right config file. You can use a --config directive to specify one.")
		// the command exits 0 here, but no table was recreated
		swallowed = err
		return nil
	}

	args := cmd.Args()
	names := make([]string, 0, cmd.NArg())
	for i := 0; i < cmd.NArg(); i++ {
		names = append(names, args.Get(i))
	}

	beans, err := db.NamesToBean(names...)
	if err != nil {
		refusal = "refused_not_found" // a name that matches no table is the operator's input
		return err
	}
	span.SetAttributes(attribute.Int64("db_tables_recreated", int64(len(beans))))
	recreateTables := base.RecreateTables(beans...)

	return db.InitEngineWithMigration(trace.ContextWithSpan(context.Background(), span), func(ctx context.Context, x db.EngineMigration) error {
		if err := modelmigration.EnsureUpToDate(ctx, x); err != nil {
			return err
		}
		return recreateTables(x)
	})
}

func setupDoctorDefaultLogger(cmd *cli.Command, colorize bool) {
	// Silence the default loggers
	setupConsoleLogger(log.FATAL, log.CanColorStderr, os.Stderr)

	logFile := cmd.String("log-file")
	switch logFile {
	case "":
		return // if no doctor log-file is set, do not show any log from default logger
	case "-":
		setupConsoleLogger(log.TRACE, colorize, os.Stdout)
	default:
		logFile, _ = filepath.Abs(logFile)
		writeMode := log.WriterMode{Level: log.TRACE, WriterOption: log.WriterFileOption{FileName: logFile}}
		writer, err := log.NewEventWriter("console-to-file", "file", writeMode)
		if err != nil {
			log.FallbackErrorf("unable to create file log writer: %v", err)
			return
		}
		log.GetManager().GetLogger(log.DEFAULT).ReplaceAllWriters(writer)
	}
}

func runDoctorCheck(ctx context.Context, cmd *cli.Command) (err error) {
	ctx, span := tracer.Start(ctx, "doctor_run", trace.WithAttributes(
		attribute.Bool("doctor_list", cmd.IsSet("list")),
		attribute.Bool("doctor_run_all", cmd.Bool("all")),
		attribute.Bool("doctor_run_default", cmd.Bool("default")),
		attribute.Bool("doctor_fix", cmd.Bool("fix")),
		attribute.StringSlice("doctor_checks_requested", cmd.StringSlice("run")),
		attribute.Int64("doctor_checks_available", int64(len(doctor.Checks))),
		attribute.Int64("doctor_checks_default_available", int64(countDefaultChecks())),
	))
	var outcome string
	var selected []string
	defer func() {
		span.SetAttributes(attribute.StringSlice("doctor_checks_selected", selected))
		endSpan(span, outcome, err)
	}()
	colorize := log.CanColorStdout
	if cmd.IsSet("color") {
		colorize = cmd.Bool("color")
	}

	setupDoctorDefaultLogger(cmd, colorize)

	// Finally redirect the default golang's log to here
	golog.SetFlags(0)
	golog.SetPrefix("")
	golog.SetOutput(log.LoggerToWriter(log.GetLogger(log.DEFAULT).Info))

	if cmd.IsSet("list") {
		w := tabwriter.NewWriter(os.Stdout, 0, 8, 1, '\t', 0)
		_, _ = w.Write([]byte("Default\tName\tTitle\n"))
		doctor.SortChecks(doctor.Checks)
		for _, check := range doctor.Checks {
			if check.IsDefault {
				_, _ = w.Write([]byte{'*'})
			}
			_, _ = w.Write([]byte{'\t'})
			_, _ = w.Write([]byte(check.Name))
			_, _ = w.Write([]byte{'\t'})
			_, _ = w.Write([]byte(check.Title))
			_, _ = w.Write([]byte{'\n'})
		}
		outcome = "listed"
		return w.Flush()
	}

	var checks []*doctor.Check
	if cmd.Bool("all") {
		checks = make([]*doctor.Check, len(doctor.Checks))
		copy(checks, doctor.Checks)
	} else if cmd.IsSet("run") {
		addDefault := cmd.Bool("default")
		runNamesSet := container.SetOf(cmd.StringSlice("run")...)
		for _, check := range doctor.Checks {
			if (addDefault && check.IsDefault) || runNamesSet.Contains(check.Name) {
				checks = append(checks, check)
				runNamesSet.Remove(check.Name)
			}
		}
		if len(runNamesSet) > 0 {
			outcome = "refused_unknown_checks"
			return fmt.Errorf("unknown checks: %q", strings.Join(runNamesSet.Values(), ","))
		}
	} else {
		for _, check := range doctor.Checks {
			if check.IsDefault {
				checks = append(checks, check)
			}
		}
	}
	for _, check := range checks {
		selected = append(selected, check.Name)
	}
	return doctor.RunChecks(ctx, colorize, cmd.Bool("fix"), checks)
}

// countDefaultChecks counts the registered checks marked default, apart from the selection runDoctorCheck makes
func countDefaultChecks() (n int) {
	for _, c := range doctor.Checks {
		if c.IsDefault {
			n++
		}
	}
	return n
}
