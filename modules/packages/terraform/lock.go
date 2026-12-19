// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package terraform

import (
	"context"
	"errors"
	"io"
	"time"

	"gitea.dev/models/db"
	packages_model "gitea.dev/models/packages"
	"gitea.dev/modules/json"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"xorm.io/builder"
)

var tracer = otel.Tracer("gitea.dev/modules/packages/terraform")

const LockFile = "terraform.lock"

// LockInfo is the metadata for a terraform lock.
type LockInfo struct {
	ID        string    `json:"ID"`
	Operation string    `json:"Operation"`
	Info      string    `json:"Info"`
	Who       string    `json:"Who"`
	Version   string    `json:"Version"`
	Created   time.Time `json:"Created"`
	Path      string    `json:"Path"`
}

func (l *LockInfo) IsLocked() bool {
	return l.ID != ""
}

func ParseLockInfo(r io.Reader) (*LockInfo, error) {
	var lock LockInfo
	err := json.NewDecoder(r).Decode(&lock)
	if err != nil {
		return nil, err
	}
	// ID is required. Rest is less important.
	if lock.ID == "" {
		return nil, util.NewInvalidArgumentErrorf("terraform lock is missing an ID")
	}
	return &lock, nil
}

// GetLock returns the terraform lock for the given package.
// Lock is empty if no lock exists.
func GetLock(ctx context.Context, packageID int64) (LockInfo, error) {
	var lock LockInfo
	locks, err := packages_model.GetPropertiesByName(ctx, packages_model.PropertyTypePackage, packageID, LockFile)
	if err != nil {
		return lock, err
	}
	if len(locks) == 0 || locks[0].Value == "" {
		return lock, nil
	}

	err = json.Unmarshal([]byte(locks[0].Value), &lock)
	return lock, err
}

// SetLock sets the terraform lock for the given package.
func SetLock(ctx context.Context, packageID int64, lock *LockInfo) error {
	jsonBytes, err := json.Marshal(lock)
	if err != nil {
		return err
	}

	return updateLock(ctx, "set", packageID, string(jsonBytes), builder.Eq{"value": ""})
}

// RemoveLock removes the terraform lock for the given package.
func RemoveLock(ctx context.Context, packageID int64) error {
	return updateLock(ctx, "remove", packageID, "", builder.Neq{"value": ""})
}

func updateLock(ctx context.Context, op string, refID int64, value string, cond builder.Cond) (err error) {
	var existed, heldBefore bool
	var rows int64
	outcome := "failed"
	ctx, span := tracer.Start(ctx, "terraform_lock_update", trace.WithAttributes(
		attribute.Int64("package_id", refID),
		attribute.String("terraform_lock_op", op),
	))
	defer func() {
		span.SetAttributes(
			attribute.Bool("terraform_lock_property_existed", existed),
			attribute.Bool("terraform_lock_held_before", heldBefore),
			attribute.Int64("terraform_lock_rows_affected", rows),
			attribute.String("outcome", outcome),
		)
		if outcome == "failed" {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()

	pp, ok, err := db.Get[packages_model.PackageProperty](ctx, builder.Eq{"ref_type": packages_model.PropertyTypePackage, "ref_id": refID, "`name`": LockFile})
	if err != nil {
		return err
	}
	if ok {
		existed, heldBefore = true, pp.Value != ""
		n, err := db.GetEngine(ctx).ID(pp.ID).And(cond).Cols("value").Update(&packages_model.PackageProperty{Value: value})
		if err != nil {
			return err
		}
		rows = n
		if n == 0 {
			// the lock was not in the state the operation needs: held when setting, free when removing
			outcome = "refused_conflict"
			return errors.New("failed to update lock state")
		}

		outcome = "updated"
		return nil
	}
	if _, err = packages_model.InsertProperty(ctx, packages_model.PropertyTypePackage, refID, LockFile, value); err != nil {
		return err
	}
	rows, outcome = 1, "inserted"
	return nil
}
