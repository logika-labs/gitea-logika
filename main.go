// Copyright 2014 The Gogs Authors. All rights reserved.
// Copyright 2016 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package main

import (
	"context"
	_ "embed"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"gitea.dev/cmd"
	"gitea.dev/modules/log"
	"gitea.dev/modules/setting"
	"gitea.dev/services/gitproxy"

	// register supported doc types
	_ "gitea.dev/modules/markup/console"
	_ "gitea.dev/modules/markup/csv"
	_ "gitea.dev/modules/markup/jupyter"
	_ "gitea.dev/modules/markup/markdown"
	_ "gitea.dev/modules/markup/orgmode"

	"github.com/urfave/cli/v3"
	"logika.host/logikaotel"
)

// these flags will be set by the build flags
var (
	Version = "development" // program version for this build
	Tags    = ""            // the Golang build tags
)

func init() {
	setting.AppVer = Version
	setting.AppBuiltWith = formatBuiltWith()
	setting.AppStartTime = time.Now().UTC()
}

//go:embed logika.json
var logikaLedger []byte

func main() {
	gitproxy.MaybeTunnel()
	shutdownLogika := startLogika()
	log.OsExiter = func(code int) {
		shutdownLogika()
		os.Exit(code)
	}
	cli.OsExiter = func(code int) {
		log.GetManager().Close()
		shutdownLogika()
		os.Exit(code)
	}
	app := cmd.NewMainApp(cmd.AppVersion{Version: Version, Extra: formatBuiltWith()})
	_ = cmd.RunMainApp(app, os.Args...) // all errors should have been handled by the RunMainApp
	// flush the queued logs before exiting, it is a MUST, otherwise there will be log loss
	log.GetManager().Close()
	shutdownLogika()
}

// startLogika exports to Logika only where the deploy gives an SDK key: most Gitea instances run without one.
func startLogika() func() {
	if os.Getenv("OTEL_EXPORTER_OTLP_HEADERS") == "" {
		return func() {}
	}
	ledger, err := logikaotel.ParseLedger(logikaLedger)
	if err != nil {
		log.Fatal("Unable to parse the embedded logika.json: %v", err)
	}
	inst, err := logikaotel.Start(context.Background(),
		logikaotel.WithServiceVersion(Version),
		logikaotel.WithLedgerData(ledger),
	)
	if err != nil {
		log.Fatal("Unable to start Logika: %v", err)
	}
	log.ExportToOpenTelemetry(inst.LoggerProvider())
	return sync.OnceFunc(func() { _ = inst.Shutdown(context.Background()) })
}

func formatBuiltWith() string {
	version := runtime.Version()
	if len(Tags) == 0 {
		return " built with " + version
	}

	return " built with " + version + " : " + strings.ReplaceAll(Tags, " ", ", ")
}
