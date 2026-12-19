// Copyright 2017 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"context"
	"fmt"
	"strings"

	"gitea.dev/models/db"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"xorm.io/builder"
)

// ErrRedirectNotExist represents a "RedirectNotExist" kind of error.
type ErrRedirectNotExist struct {
	OwnerID  int64
	RepoName string
}

// IsErrRedirectNotExist check if an error is an ErrRepoRedirectNotExist.
func IsErrRedirectNotExist(err error) bool {
	_, ok := err.(ErrRedirectNotExist)
	return ok
}

func (err ErrRedirectNotExist) Error() string {
	return fmt.Sprintf("repository redirect does not exist [uid: %d, name: %s]", err.OwnerID, err.RepoName)
}

func (err ErrRedirectNotExist) Unwrap() error {
	return util.ErrNotExist
}

// Redirect represents that a repo name should be redirected to another
type Redirect struct {
	ID             int64  `xorm:"pk autoincr"`
	OwnerID        int64  `xorm:"UNIQUE(s)"`
	LowerName      string `xorm:"UNIQUE(s) INDEX NOT NULL"`
	RedirectRepoID int64  // repoID to redirect to
}

// TableName represents real table name in database
func (Redirect) TableName() string {
	return "repo_redirect"
}

func init() {
	db.RegisterModel(new(Redirect))
}

// LookupRedirect look up if a repository has a redirect name
func LookupRedirect(ctx context.Context, ownerID int64, repoName string) (int64, error) {
	repoName = strings.ToLower(repoName)
	redirect, has, err := db.Get[Redirect](ctx, builder.Eq{"owner_id": ownerID, "lower_name": repoName})
	if err != nil {
		return 0, err
	} else if !has {
		return 0, ErrRedirectNotExist{OwnerID: ownerID, RepoName: repoName}
	}
	return redirect.RedirectRepoID, nil
}

// NewRedirect create a new repo redirect
func NewRedirect(ctx context.Context, ownerID, repoID int64, oldRepoName, newRepoName string) (err error) {
	oldRepoName = strings.ToLower(oldRepoName)
	newRepoName = strings.ToLower(newRepoName)
	ctx, span := tracer.Start(ctx, "repo_redirect_create", trace.WithAttributes(
		attribute.Int64("owner_id", ownerID),
		attribute.Int64("repo_id", repoID),
		attribute.Bool("repo_name_changed", oldRepoName != newRepoName),
	))
	outcome := "failed"
	defer func() {
		if err == nil {
			span.SetAttributes(
				attribute.Int64("redirect_old_name_rows_after", countSQL(ctx, "SELECT COUNT(*) FROM `repo_redirect` WHERE owner_id = ? AND lower_name = ?", ownerID, oldRepoName)),
				attribute.Int64("redirect_repo_id_after", countSQL(ctx, "SELECT redirect_repo_id FROM `repo_redirect` WHERE owner_id = ? AND lower_name = ?", ownerID, oldRepoName)),
				attribute.Int64("redirect_new_name_rows_after", countSQL(ctx, "SELECT COUNT(*) FROM `repo_redirect` WHERE owner_id = ? AND lower_name = ?", ownerID, newRepoName)),
			)
		}
		endSpan(span, outcome, err)
	}()

	if err = DeleteRedirect(ctx, ownerID, newRepoName); err != nil {
		return err
	}

	if err = db.Insert(ctx, &Redirect{
		OwnerID:        ownerID,
		LowerName:      oldRepoName,
		RedirectRepoID: repoID,
	}); err != nil {
		return err
	}
	outcome = "done"
	return nil
}

// DeleteRedirect delete any redirect from the specified repo name to
// anything else
func DeleteRedirect(ctx context.Context, ownerID int64, repoName string) (err error) {
	repoName = strings.ToLower(repoName)
	ctx, span := tracer.Start(ctx, "repo_redirect_delete", trace.WithAttributes(
		attribute.Int64("owner_id", ownerID),
		attribute.Int64("redirect_name_rows_before", countSQL(ctx, "SELECT COUNT(*) FROM `repo_redirect` WHERE owner_id = ? AND lower_name = ?", ownerID, repoName)),
		attribute.Int64("redirect_rows_total_before", countSQL(ctx, "SELECT COUNT(*) FROM `repo_redirect`")),
	))
	outcome := "failed"
	defer func() {
		if err == nil {
			span.SetAttributes(
				attribute.Int64("redirect_name_rows_after", countSQL(ctx, "SELECT COUNT(*) FROM `repo_redirect` WHERE owner_id = ? AND lower_name = ?", ownerID, repoName)),
				attribute.Int64("redirect_rows_total_after", countSQL(ctx, "SELECT COUNT(*) FROM `repo_redirect`")),
			)
		}
		endSpan(span, outcome, err)
	}()
	if _, err = db.GetEngine(ctx).Delete(&Redirect{OwnerID: ownerID, LowerName: repoName}); err != nil {
		return err
	}
	outcome = "done"
	return nil
}
