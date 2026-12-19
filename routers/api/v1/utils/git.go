// Copyright 2021 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package utils

import (
	"errors"
	"strings"

	git_model "gitea.dev/models/git"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/modules/git"
	"gitea.dev/modules/reqctx"
	"gitea.dev/modules/util"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

type RefCommit struct {
	InputRef string
	RefName  git.RefName
	Commit   *git.Commit
	CommitID string
}

// ResolveRefCommit resolve ref to a commit if it exists.
// inputRef may be a short branch/tag name, a commit ID, or a fully-qualified
// git ref (e.g. refs/heads/main, refs/tags/v1.0) for GitHub client compatibility.
func ResolveRefCommit(ctx reqctx.RequestContext, repo *repo_model.Repository, inputRef string, minCommitIDLen ...int) (_ *RefCommit, err error) {
	refCommit := RefCommit{InputRef: inputRef}
	_, span := tracer.Start(ctx, "api_ref_resolve", trace.WithAttributes(
		attribute.Int64("repo_id", repo.ID),
		attribute.Bool("ref_input_is_full", strings.HasPrefix(inputRef, "refs/")),
		attribute.Int64("ref_input_length", int64(len(inputRef)))))
	var branchExists, tagExists, isCommitID bool
	defer func() {
		span.SetAttributes(
			attribute.Bool("ref_branch_exists", branchExists),
			attribute.Bool("ref_tag_exists", tagExists),
			attribute.Bool("ref_input_is_commit_id", isCommitID),
			attribute.String("ref_resolved_kind", refKind(refCommit.RefName)))
		outcome := "resolved"
		switch {
		case err != nil && refCommit.RefName == "":
			outcome = "refused_no_such_ref"
		case err != nil && git.IsErrNotExist(err):
			outcome = "refused_commit_not_found"
		case err != nil:
			outcome = "failed"
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.SetAttributes(attribute.String("outcome", outcome))
		span.End()
	}()

	var testRefBranch, testRefTag git.RefName
	if strings.HasPrefix(inputRef, "refs/") {
		// Fully-qualified refs first so clients can pass unambiguous names.
		testRef := git.RefName(inputRef)
		if testRef.IsBranch() {
			testRefBranch = testRef
		} else if testRef.IsTag() {
			testRefTag = testRef
		}
	} else {
		testRefBranch, testRefTag = git.RefNameFromBranch(inputRef), git.RefNameFromTag(inputRef)
	}
	if testRefBranch != "" {
		exist, branchErr := git_model.IsBranchExist(ctx, repo.ID, testRefBranch.ShortName())
		if branchErr != nil {
			span.RecordError(branchErr) // resolution goes on as if the branch did not exist
		}
		if branchExists = exist; exist {
			refCommit.RefName = testRefBranch
		}
	}
	if testRefTag != "" {
		if tagExists = git.IsTagExist(ctx, repo, testRefTag.ShortName()); tagExists {
			refCommit.RefName = testRefTag
		}
	}
	isCommitID = git.IsStringValidObjectID(git.ObjectFormatFromName(repo.ObjectFormatName), inputRef, minCommitIDLen...)
	if refCommit.RefName == "" && isCommitID {
		refCommit.RefName = git.RefNameFromCommit(inputRef)
	}
	if refCommit.RefName == "" {
		return nil, git.ErrNotExist{ID: inputRef}
	}

	gitRepo, err := git.RepositoryFromRequestContextOrOpen(ctx, repo)
	if err != nil {
		return nil, err
	}
	if refCommit.Commit, err = gitRepo.GetCommit(ctx, refCommit.RefName.String()); err != nil {
		return nil, err
	}
	refCommit.CommitID = refCommit.Commit.ID.String()
	return &refCommit, nil
}

func refKind(ref git.RefName) string {
	switch {
	case ref == "":
		return ""
	case ref.IsBranch():
		return "branch"
	case ref.IsTag():
		return "tag"
	}
	return "commit"
}

func NewRefCommit(refName git.RefName, commit *git.Commit) *RefCommit {
	return &RefCommit{InputRef: refName.ShortName(), RefName: refName, Commit: commit, CommitID: commit.ID.String()}
}

// GetGitRefs return git references based on filter
func GetGitRefs(ctx *context.APIContext, filter string) (refs []*git.Reference, _ string, err error) {
	_, span := tracer.Start(ctx, "api_git_refs_list", trace.WithAttributes(attribute.String("git_ref_filter", filter)))
	prefix := "refs/" + filter
	defer func() {
		outside := 0
		for _, ref := range refs {
			if !strings.HasPrefix(ref.Name, prefix) {
				outside++
			}
		}
		span.SetAttributes(attribute.Int64("refs_listed", int64(len(refs))), attribute.Int64("refs_outside_filter", int64(outside)),
			attribute.String("outcome", util.Iif(err == nil, "listed", "failed")))
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()
	if ctx.Repo.GitRepo == nil {
		return nil, "", errors.New("no open git repo found in context")
	}
	if len(filter) > 0 {
		filter = "refs/" + filter
	}
	refs, err = ctx.Repo.GitRepo.GetRefsFiltered(ctx, filter)
	return refs, "GetRefsFiltered", err
}
