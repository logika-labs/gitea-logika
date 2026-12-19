// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package project

import (
	"context"

	"gitea.dev/models/db"
	project_model "gitea.dev/models/project"
	"gitea.dev/modules/optional"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// UpdateProjectOptions represents updatable project fields. Fields with no value are left unchanged.
type UpdateProjectOptions struct {
	Title       optional.Option[string]
	Description optional.Option[string]
	CardType    optional.Option[project_model.CardType]
	IsClosed    optional.Option[bool]
}

// UpdateProject applies the provided options to the project atomically.
func UpdateProject(ctx context.Context, project *project_model.Project, opts UpdateProjectOptions) (err error) {
	var fields []string
	attrs := projectStateAttrs(project, "before")
	if opts.Title.Has() {
		fields = append(fields, "title")
		attrs = append(attrs, attribute.String("project_title_digest_requested", digest(opts.Title.Value())))
	}
	if opts.Description.Has() {
		fields = append(fields, "description")
		attrs = append(attrs, attribute.String("project_description_digest_requested", digest(opts.Description.Value())))
	}
	if opts.CardType.Has() {
		fields = append(fields, "card_type")
		attrs = append(attrs, attribute.Int("project_card_type_requested", int(opts.CardType.Value())))
	}
	if opts.IsClosed.Has() {
		fields = append(fields, "is_closed")
		attrs = append(attrs, attribute.Bool("project_closed_requested", opts.IsClosed.Value()))
	}
	attrs = append(attrs, attribute.Int64("project_id", project.ID), attribute.StringSlice("project_fields_requested", fields))
	ctx, span := tracer.Start(ctx, "project_update", trace.WithAttributes(attrs...))
	defer func() {
		outcome := "done"
		if err != nil {
			outcome = "failed"
			failSpan(span, err)
		}
		span.SetAttributes(attribute.String("outcome", outcome))
		if stored, getErr := project_model.GetProjectByID(ctx, project.ID); getErr != nil {
			failSpan(span, getErr)
		} else {
			span.SetAttributes(projectStateAttrs(stored, "after")...)
		}
		span.End()
	}()
	return db.WithTx(ctx, func(ctx context.Context) error {
		project.Title = opts.Title.ValueOrDefault(project.Title)
		project.Description = opts.Description.ValueOrDefault(project.Description)
		project.CardType = opts.CardType.ValueOrDefault(project.CardType)
		if err := project_model.UpdateProject(ctx, project); err != nil {
			return err
		}
		if opts.IsClosed.Has() && opts.IsClosed.Value() != project.IsClosed {
			if err := project_model.ChangeProjectStatus(ctx, project, opts.IsClosed.Value()); err != nil {
				return err
			}
		}
		return nil
	})
}
