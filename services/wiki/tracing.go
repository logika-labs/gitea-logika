// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package wiki

import (
	"context"
	"errors"
	"strings"

	"gitea.dev/models/db"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unit"
	"gitea.dev/modules/git"
	"gitea.dev/modules/git/gitcmd"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/services/wiki")

func failSpan(span trace.Span, err error) {
	span.RecordError(err)
	span.SetStatus(codes.Error, err.Error())
}

// wikiTreeFiles lists the files on the wiki's default branch, apart from the write's own lookup
func wikiTreeFiles(ctx context.Context, repo *repo_model.Repository) ([]string, error) {
	if !git.IsBranchExist(ctx, repo.WikiStorageRepo(), repo.DefaultWikiBranch) {
		return nil, nil
	}
	stdout, _, err := gitcmd.NewCommand("ls-tree", "-r", "-z", "--name-only").
		AddDynamicArguments(git.BranchPrefix + repo.DefaultWikiBranch).
		WithRepo(repo.WikiStorageRepo()).RunStdString(ctx)
	if err != nil {
		return nil, err
	}
	var files []string
	for f := range strings.SplitSeq(stdout, "\x00") {
		if f != "" {
			files = append(files, f)
		}
	}
	return files, nil
}

// countPageFiles counts the files a page may be stored as: its unescaped ".md" name or its escaped git path
func countPageFiles(files []string, page WebPath) int64 {
	if page == "" {
		return 0
	}
	unescaped, gitPath := string(page)+".md", WebPathToGitPath(page)
	var n int64
	for _, f := range files {
		if f == unescaped || f == gitPath {
			n++
		}
	}
	return n
}

// setWikiTreeAttrs logs the wiki's file count and the files of the page (and the old page of a rename) as stored now
func setWikiTreeAttrs(ctx context.Context, span trace.Span, repo *repo_model.Repository, suffix string, page, oldPage WebPath) {
	files, err := wikiTreeFiles(ctx, repo)
	if err != nil {
		failSpan(span, err)
		return
	}
	span.SetAttributes(
		attribute.Int64("wiki_pages_"+suffix, int64(len(files))),
		attribute.Int64("wiki_page_files_"+suffix, countPageFiles(files, page)),
	)
	if oldPage != "" {
		span.SetAttributes(attribute.Int64("wiki_old_page_files_"+suffix, countPageFiles(files, oldPage)))
	}
}

func wikiWriteOutcome(span trace.Span, err error) string {
	switch {
	case err == nil:
		return "done"
	case errors.As(err, new(repo_model.ErrRepoIsArchived)):
		return "refused_archived"
	case repo_model.IsErrWikiReservedName(err):
		return "refused_reserved_name"
	case repo_model.IsErrWikiAlreadyExist(err):
		return "refused_already_exists"
	case errors.Is(err, util.ErrNotExist):
		return "refused_not_found"
	case git.IsErrPushRejected(err):
		return "refused_push_rejected" // a pre-receive hook of the wiki refused it
	}
	failSpan(span, err)
	return "failed"
}

func countWikiUnits(ctx context.Context, repoID int64) int64 {
	n, err := db.GetEngine(ctx).Table("repo_unit").Where("repo_id = ? AND `type` = ?", repoID, unit.TypeWiki).Count()
	if err != nil {
		failSpan(trace.SpanFromContext(ctx), err)
		return -1
	}
	return n
}

func readDefaultWikiBranch(ctx context.Context, repoID int64) string {
	var branch string
	if _, err := db.GetEngine(ctx).Table("repository").Where("id = ?", repoID).Cols("default_wiki_branch").Get(&branch); err != nil {
		failSpan(trace.SpanFromContext(ctx), err)
	}
	return branch
}
