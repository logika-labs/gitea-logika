// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package convert

import (
	"context"

	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unit"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/services/convert")

func actorAttrs(doer *user_model.User) []attribute.KeyValue {
	if doer == nil {
		return []attribute.KeyValue{attribute.Int64("actor_id", 0), attribute.Bool("actor_is_admin", false)}
	}
	return []attribute.KeyValue{attribute.Int64("actor_id", doer.ID), attribute.Bool("actor_is_admin", doer.IsAdmin)}
}

func endSpan(span trace.Span, err error) {
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.End()
}

// rowFilterCounts tallies a list conversion that hides the rows its doer may not read.
type rowFilterCounts struct {
	listed, hidden, droppedRows, unloaded int
	owned, public, unitDisabled           int
	dropErr                               error
	withUnits                             bool // whether consider judges each row's unit and publicity
}

// consider counts what the doer is owed for a row independently of the permission check:
// its own repositories, and public ones for a signed-in unrestricted user, are readable whenever the row's unit is on.
func (r *rowFilterCounts) consider(ctx context.Context, doer *user_model.User, repo *repo_model.Repository, isPull bool) {
	unitType := util.Iif(isPull, unit.TypePullRequests, unit.TypeIssues)
	switch {
	case !repo.UnitEnabled(ctx, unitType):
		r.unitDisabled++
	case doer != nil && doer.ID == repo.OwnerID:
		r.owned++
	case !repo.IsPrivate && doer != nil && doer.ID > 0 && !doer.IsRestricted && repo.LoadOwner(ctx) == nil && repo.Owner.Visibility.IsPublic():
		r.public++
	}
}

func (r *rowFilterCounts) dropped(span trace.Span, err error) {
	r.droppedRows++
	span.RecordError(err)
	if r.dropErr == nil {
		r.dropErr = err
	}
}

func (r *rowFilterCounts) end(span trace.Span, err error) {
	span.SetAttributes(
		attribute.Int("rows_listed", r.listed),
		attribute.Int("rows_hidden", r.hidden),
		attribute.Int("rows_dropped", r.droppedRows),
		attribute.Int("rows_unloaded", r.unloaded),
		attribute.Int("rows_actor_owned", r.owned),
		attribute.String("outcome", util.Iif(err == nil, "done", "failed")),
	)
	if r.withUnits {
		span.SetAttributes(attribute.Int("rows_public", r.public), attribute.Int("rows_unit_disabled", r.unitDisabled))
	}
	if err == nil && r.dropErr != nil {
		span.SetStatus(codes.Error, r.dropErr.Error())
	}
	endSpan(span, err)
}
