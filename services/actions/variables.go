// Copyright 2024 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package actions

import (
	"context"
	"errors"

	actions_model "gitea.dev/models/actions"
	"gitea.dev/modules/util"
	secret_service "gitea.dev/services/secrets"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// startVariableWrite opens the event of one variable write; the data is logged by its size only
func startVariableWrite(ctx context.Context, op string, ownerID, repoID int64, name string) (context.Context, trace.Span) {
	return tracer.Start(ctx, "actions_variable_write", trace.WithAttributes(
		attribute.String("variable_op", op),
		attribute.Int64("owner_id", ownerID),
		attribute.Int64("repo_id", repoID),
		attribute.String("variable_name", name),
	))
}

// finishVariableWrite tells a refusal of the caller's input from a failure of ours
func finishVariableWrite(span trace.Span, err error) {
	switch {
	case err == nil:
		finishSpan(span, nil, "done")
	case errors.Is(err, util.ErrInvalidArgument):
		finishSpan(span, nil, "refused_invalid_name")
	case errors.Is(err, util.ErrNotExist):
		finishSpan(span, nil, "refused_not_found")
	case errors.Is(err, util.ErrAlreadyExist):
		finishSpan(span, nil, "refused_already_exists")
	default:
		finishSpan(span, err, "failed")
	}
}

func CreateVariable(ctx context.Context, ownerID, repoID int64, name, data, description string) (_ *actions_model.ActionVariable, err error) {
	ctx, span := startVariableWrite(ctx, "create", ownerID, repoID, name)
	defer func() { finishVariableWrite(span, err) }()
	if err := secret_service.ValidateName(name); err != nil {
		return nil, err
	}

	v, err := actions_model.InsertVariable(ctx, ownerID, repoID, name, util.NormalizeStringEOL(data), description)
	if err != nil {
		return nil, err
	}
	span.SetAttributes(
		attribute.Int64("variable_id", v.ID),
		attribute.Int64("variable_data_bytes_in", int64(len(data))),
		attribute.Int64("variable_data_bytes_stored", int64(len(v.Data))),
	)

	return v, nil
}

func UpdateVariableNameData(ctx context.Context, variable *actions_model.ActionVariable) (_ bool, err error) {
	ctx, span := startVariableWrite(ctx, "update", variable.OwnerID, variable.RepoID, variable.Name)
	span.SetAttributes(attribute.Int64("variable_id", variable.ID), attribute.Int64("variable_data_bytes_in", int64(len(variable.Data))))
	defer func() { finishVariableWrite(span, err) }()
	if err := secret_service.ValidateName(variable.Name); err != nil {
		return false, err
	}

	variable.Data = util.NormalizeStringEOL(variable.Data)

	updated, err := actions_model.UpdateVariableCols(ctx, variable, "name", "data", "description")
	span.SetAttributes(attribute.Int64("variable_data_bytes_stored", int64(len(variable.Data))), attribute.Bool("variable_updated", updated))
	return updated, err
}

func DeleteVariableByID(ctx context.Context, variableID int64) (err error) {
	ctx, span := tracer.Start(ctx, "actions_variable_write", trace.WithAttributes(
		attribute.String("variable_op", "delete"),
		attribute.Int64("variable_id", variableID),
	))
	defer func() { finishVariableWrite(span, err) }()
	return actions_model.DeleteVariable(ctx, variableID)
}

func DeleteVariableByName(ctx context.Context, ownerID, repoID int64, name string) (err error) {
	ctx, span := startVariableWrite(ctx, "delete", ownerID, repoID, name)
	defer func() { finishVariableWrite(span, err) }()
	v, err := GetVariable(ctx, actions_model.FindVariablesOpts{
		OwnerID: ownerID,
		RepoID:  repoID,
		Name:    name,
	})
	if err != nil {
		return err
	}
	span.SetAttributes(attribute.Int64("variable_id", v.ID), attribute.Int64("variable_found_owner_id", v.OwnerID), attribute.Int64("variable_found_repo_id", v.RepoID))

	return actions_model.DeleteVariable(ctx, v.ID)
}

func GetVariable(ctx context.Context, opts actions_model.FindVariablesOpts) (*actions_model.ActionVariable, error) {
	vars, err := actions_model.FindVariables(ctx, opts)
	if err != nil {
		return nil, err
	}
	if len(vars) != 1 {
		return nil, util.NewNotExistErrorf("variable not found")
	}
	return vars[0], nil
}
