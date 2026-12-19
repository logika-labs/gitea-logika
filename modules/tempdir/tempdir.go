// Copyright 2025 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package tempdir

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"gitea.dev/modules/log"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/modules/tempdir")

type TempDir struct {
	// base is the base directory for temporary files, it must exist before accessing and won't be created automatically.
	// for example: base="/system-tmpdir", sub="gitea-tmp"
	base, sub string
}

func (td *TempDir) JoinPath(elems ...string) string {
	return filepath.Join(append([]string{td.base, td.sub}, filepath.Join(elems...))...)
}

// MkdirAllSub works like os.MkdirAll, but the base directory must exist
func (td *TempDir) MkdirAllSub(dir string) (string, error) {
	if _, err := os.Stat(td.base); err != nil {
		return "", err
	}
	full := filepath.Join(td.base, td.sub, dir)
	if err := os.MkdirAll(full, os.ModePerm); err != nil {
		return "", err
	}
	return full, nil
}

func (td *TempDir) prepareDirWithPattern(elems ...string) (dir, pattern string, err error) {
	if _, err = os.Stat(td.base); err != nil {
		return "", "", err
	}
	dir, pattern = filepath.Split(filepath.Join(append([]string{td.base, td.sub}, elems...)...))
	if err = os.MkdirAll(dir, os.ModePerm); err != nil {
		return "", "", err
	}
	return dir, pattern, nil
}

// MkdirTempRandom works like os.MkdirTemp, the last path field is the "pattern"
func (td *TempDir) MkdirTempRandom(elems ...string) (string, func(), error) {
	dir, pattern, err := td.prepareDirWithPattern(elems...)
	if err != nil {
		return "", nil, err
	}
	dir, err = os.MkdirTemp(dir, pattern)
	if err != nil {
		return "", nil, err
	}
	return dir, func() {
		if err := util.RemoveAllWithRetry(dir); err != nil {
			log.Error("Failed to remove temp directory %s: %v", dir, err)
		}
	}, nil
}

// CreateTempFileRandom works like os.CreateTemp, the last path field is the "pattern"
func (td *TempDir) CreateTempFileRandom(elems ...string) (*os.File, func(), error) {
	dir, pattern, err := td.prepareDirWithPattern(elems...)
	if err != nil {
		return nil, nil, err
	}
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return nil, nil, err
	}
	filename := f.Name()
	return f, func() {
		_ = f.Close()
		if err := util.RemoveWithRetry(filename); err != nil {
			log.Error("Unable to remove temporary file: %s: Error: %v", filename, err)
		}
	}, err
}

func (td *TempDir) RemoveOutdated(d time.Duration) {
	_, span := tracer.Start(context.Background(), "tempdir_cleanup", trace.WithAttributes(
		attribute.Int64("tempdir_max_age_seconds", int64(d/time.Second)),
	))
	var removed, failed int64
	var firstErr error
	var remove func(path string)
	remove = func(path string) {
		entries, _ := os.ReadDir(path)
		for _, entry := range entries {
			full := filepath.Join(path, entry.Name())
			if entry.IsDir() {
				remove(full)
				_ = os.Remove(full) // only empty directories go, a non-empty one is expected to stay
				continue
			}
			info, err := entry.Info()
			if err == nil && time.Since(info.ModTime()) > d {
				if err = os.Remove(full); err == nil {
					removed++
				} else if !os.IsNotExist(err) {
					failed++
					firstErr = util.IfZero(firstErr, err)
				}
			}
		}
	}
	remove(td.JoinPath(""))
	span.SetAttributes(
		attribute.Int64("tempdir_files_removed", removed),
		attribute.Int64("tempdir_remove_failures", failed),
		attribute.Int64("tempdir_outdated_left", countOutdated(td.JoinPath(""), d+time.Minute)), // the margin keeps files ageing past d during the cleanup out
	)
	if firstErr != nil {
		span.RecordError(firstErr)
		span.SetStatus(codes.Error, firstErr.Error())
	}
	span.End()
}

// countOutdated counts what the cleanup left behind by a walk of its own
func countOutdated(root string, d time.Duration) (n int64) {
	_ = filepath.WalkDir(root, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return nil //nolint:nilerr // an unreadable entry can't be counted, the cleanup's own error already shows it
		}
		if info, err := entry.Info(); err == nil && time.Since(info.ModTime()) > d {
			n++
		}
		return nil
	})
	return n
}

// New create a new TempDir instance, "base" must be an existing directory,
// "sub" could be a multi-level directory and will be created if not exist
func New(base, sub string) *TempDir {
	return &TempDir{base: base, sub: sub}
}

func OsTempDir(sub string) *TempDir {
	return New(os.TempDir(), sub)
}
