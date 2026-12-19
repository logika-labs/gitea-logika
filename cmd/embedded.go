// Copyright 2020 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gitea.dev/modules/assetfs"
	"gitea.dev/modules/glob"
	"gitea.dev/modules/log"
	"gitea.dev/modules/options"
	"gitea.dev/modules/public"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/templates"
	"gitea.dev/modules/util"

	"github.com/urfave/cli/v3"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var matchedAssetFiles []assetFile

func newEmbeddedCommand() *cli.Command {
	return &cli.Command{
		Name:        "embedded",
		Usage:       "Extract embedded resources",
		Description: "A command for extracting embedded resources, like templates and images",
		Commands: []*cli.Command{
			newEmbeddedListCommand(),
			newEmbeddedViewCommand(),
			newEmbeddedExtractCommand(),
		},
	}
}

func newEmbeddedListCommand() *cli.Command {
	return &cli.Command{
		Name:   "list",
		Usage:  "List files matching the given pattern",
		Action: withCommandSpan(runList),
		Flags: []cli.Flag{
			&cli.BoolFlag{
				Name:    "include-vendored",
				Aliases: []string{"vendor"},
				Usage:   "Include files under public/vendor as well",
			},
		},
	}
}

func newEmbeddedViewCommand() *cli.Command {
	return &cli.Command{
		Name:   "view",
		Usage:  "View a file matching the given pattern",
		Action: withCommandSpan(runView),
		Flags: []cli.Flag{
			&cli.BoolFlag{
				Name:    "include-vendored",
				Aliases: []string{"vendor"},
				Usage:   "Include files under public/vendor as well",
			},
		},
	}
}

func newEmbeddedExtractCommand() *cli.Command {
	return &cli.Command{
		Name:   "extract",
		Usage:  "Extract resources",
		Action: runExtract,
		Flags: []cli.Flag{
			&cli.BoolFlag{
				Name:    "include-vendored",
				Aliases: []string{"vendor"},
				Usage:   "Include files under public/vendor as well",
			},
			&cli.BoolFlag{
				Name:  "overwrite",
				Usage: "Overwrite files if they already exist",
			},
			&cli.BoolFlag{
				Name:  "rename",
				Usage: "Rename files as {name}.bak if they already exist (overwrites previous .bak)",
			},
			&cli.BoolFlag{
				Name:  "custom",
				Usage: "Extract to the 'custom' directory as per app.ini",
			},
			&cli.StringFlag{
				Name:    "destination",
				Aliases: []string{"dest-dir"},
				Usage:   "Extract to the specified directory",
			},
		},
	}
}

type assetFile struct {
	fs   *assetfs.LayeredFS
	name string
	path string
}

func initEmbeddedExtractor(c *cli.Command) error {
	setupConsoleLogger(log.ERROR, log.CanColorStderr, os.Stderr)

	patterns, err := compileCollectPatterns(c.Args().Slice())
	if err != nil {
		return err
	}

	collectAssetFilesByPattern(c, patterns, "options", options.BuiltinAssets())
	collectAssetFilesByPattern(c, patterns, "public", public.BuiltinAssets())
	collectAssetFilesByPattern(c, patterns, "templates", templates.BuiltinAssets())

	return nil
}

func runList(_ context.Context, c *cli.Command) error {
	if err := runListDo(c); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "%v\n", err)
		return err
	}
	return nil
}

func runView(_ context.Context, c *cli.Command) error {
	if err := runViewDo(c); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "%v\n", err)
		return err
	}
	return nil
}

func runExtract(ctx context.Context, c *cli.Command) (err error) {
	_, span := tracer.Start(ctx, "embedded_extract", trace.WithAttributes(
		attribute.Int64("extract_patterns", int64(c.NArg())),
		attribute.Bool("extract_overwrite", c.Bool("overwrite")),
		attribute.Bool("extract_rename", c.Bool("rename")),
	))
	var tally extractTally
	defer func() {
		outcome := ""
		if err != nil {
			outcome = refusalOf(err)
		} else if tally.failed > 0 {
			outcome = "partial"
			span.SetStatus(codes.Error, fmt.Sprintf("%d of %d files failed to extract", tally.failed, len(matchedAssetFiles)))
		}
		span.SetAttributes(
			attribute.Int64("extract_files_matched", int64(len(matchedAssetFiles))),
			attribute.Int64("extract_files_written", tally.written),
			attribute.Int64("extract_files_skipped_existing", tally.skipped),
			attribute.Int64("extract_files_renamed", tally.renamed),
			attribute.Int64("extract_files_failed", tally.failed),
		)
		endSpan(span, outcome, err)
	}()
	if err = runExtractDo(c, span, &tally); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "%v\n", err)
		return err
	}
	return nil
}

type extractTally struct{ written, skipped, renamed, failed int64 }

func runListDo(c *cli.Command) error {
	if err := initEmbeddedExtractor(c); err != nil {
		return err
	}

	for _, a := range matchedAssetFiles {
		cprintln(c, a.path)
	}

	return nil
}

func runViewDo(c *cli.Command) error {
	if err := initEmbeddedExtractor(c); err != nil {
		return err
	}

	if len(matchedAssetFiles) == 0 {
		return util.NewNotExistErrorf("no files matched the given pattern")
	} else if len(matchedAssetFiles) > 1 {
		return util.NewInvalidArgumentErrorf("too many files matched the given pattern, try to be more specific")
	}

	data, err := matchedAssetFiles[0].fs.ReadFile(matchedAssetFiles[0].name)
	if err != nil {
		return fmt.Errorf("%s: %w", matchedAssetFiles[0].path, err)
	}

	if _, err = os.Stdout.Write(data); err != nil {
		return fmt.Errorf("%s: %w", matchedAssetFiles[0].path, err)
	}

	return nil
}

func runExtractDo(c *cli.Command, span trace.Span, tally *extractTally) error {
	if err := initEmbeddedExtractor(c); err != nil {
		return err
	}

	if c.NArg() == 0 {
		return util.NewInvalidArgumentErrorf("a list of pattern of files to extract is mandatory (e.g. '**' for all)")
	}

	destdir := "."

	if c.IsSet("destination") {
		destdir = c.String("destination")
	} else if c.Bool("custom") {
		destdir = setting.CustomPath
		cprintln(c, "Using app.ini at", setting.CustomConf)
	}

	fi, err := os.Stat(destdir)
	if errors.Is(err, os.ErrNotExist) {
		// In case Windows users attempt to provide a forward-slash path
		wdestdir := filepath.FromSlash(destdir)
		if wfi, werr := os.Stat(wdestdir); werr == nil {
			destdir = wdestdir
			fi = wfi
			err = nil
		}
	}
	if err != nil {
		return fmt.Errorf("%s: %s", destdir, err)
	} else if !fi.IsDir() {
		return util.NewInvalidArgumentErrorf("destination %q is not a directory", destdir)
	}

	cprintf(c, "Extracting to %s:\n", destdir)

	overwrite := c.Bool("overwrite")
	rename := c.Bool("rename")

	for _, a := range matchedAssetFiles {
		if err := extractAsset(c, destdir, a, overwrite, rename, tally); err != nil {
			// Non-fatal error
			tally.failed++
			span.RecordError(err)
			_, _ = fmt.Fprintf(os.Stderr, "%s: %v\n", a.path, err)
		}
	}

	return nil
}

func extractAsset(c *cli.Command, d string, a assetFile, overwrite, rename bool, tally *extractTally) error {
	dest := filepath.Join(d, filepath.FromSlash(a.path))
	dir := filepath.Dir(dest)

	data, err := a.fs.ReadFile(a.name)
	if err != nil {
		return fmt.Errorf("%s: %w", a.path, err)
	}

	if err := os.MkdirAll(dir, os.ModePerm); err != nil {
		return fmt.Errorf("%s: %w", dir, err)
	}

	perms := os.ModePerm & 0o666

	fi, err := os.Lstat(dest)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%s: %w", dest, err)
		}
	} else if !overwrite && !rename {
		cprintf(c, "%s already exists; skipped.\n", dest)
		tally.skipped++
		return nil
	} else if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s already exists, but it's not a regular file", dest)
	} else if rename {
		if err := os.Rename(dest, dest+".bak"); err != nil {
			return fmt.Errorf("error creating backup for %s: %w", dest, err)
		}
		tally.renamed++
		// Attempt to respect file permissions mask (even if user:group will be set anew)
		perms = fi.Mode()
	}

	file, err := os.OpenFile(dest, os.O_WRONLY|os.O_TRUNC|os.O_CREATE, perms)
	if err != nil {
		return fmt.Errorf("%s: %w", dest, err)
	}
	defer file.Close()

	if _, err = file.Write(data); err != nil {
		return fmt.Errorf("%s: %w", dest, err)
	}

	cprintln(c, dest)
	tally.written++

	return nil
}

func collectAssetFilesByPattern(c *cli.Command, globs []glob.Glob, path string, layer *assetfs.Layer) {
	fs := assetfs.Layered(layer)
	files, err := fs.ListAllFiles(".", true)
	if err != nil {
		log.Error("Error listing files in %q: %v", path, err)
		return
	}
	for _, name := range files {
		if path == "public" &&
			strings.HasPrefix(name, "vendor/") &&
			!c.Bool("include-vendored") {
			continue
		}
		matchName := path + "/" + name
		for _, g := range globs {
			if g.Match(matchName) {
				matchedAssetFiles = append(matchedAssetFiles, assetFile{fs: fs, name: name, path: path + "/" + name})
				break
			}
		}
	}
}

func compileCollectPatterns(args []string) (_ []glob.Glob, err error) {
	if len(args) == 0 {
		args = []string{"**"}
	}
	pat := make([]glob.Glob, len(args))
	for i := range args {
		if pat[i], err = glob.Compile(args[i], '/'); err != nil {
			return nil, fmt.Errorf("invalid glob pattern %q: %w", args[i], err)
		}
	}
	return pat, nil
}
