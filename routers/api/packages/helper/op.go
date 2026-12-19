// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package helper

import (
	"errors"
	"fmt"
	"net/http"

	packages_model "gitea.dev/models/packages"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/util"
	"gitea.dev/services/context"
	packages_service "gitea.dev/services/packages"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/routers/api/packages")

type packageOpKeyType struct{}

var packageOpKey packageOpKeyType

// PackageOp is one package registry handler's unit of work, logged as a span closed with its outcome.
type PackageOp struct {
	ctx     *context.Context
	span    trace.Span
	outcome string
	err     error

	filesCounted                          bool
	filesMatched, filesDeleted, filesLeft int
}

// StartPackageOp opens the handler's span under the request's; apiError and ServePackageFile report to it. Defer End right after.
func StartPackageOp(ctx *context.Context, name string, packageType packages_model.Type, attrs ...attribute.KeyValue) *PackageOp {
	attrs = append(attrs,
		attribute.String("package_type", string(packageType)),
		attribute.Int64("package_type_size_limit", TypeSizeLimit(packageType)),
	)
	if ctx.Package != nil && ctx.Package.Owner != nil {
		attrs = append(attrs, attribute.Int64("owner_id", ctx.Package.Owner.ID), attribute.Int("package_access_had", int(ctx.Package.AccessMode)))
	}
	if v := firstPathParam(ctx, "packagename", "name", "package", "id", "image"); v != "" {
		attrs = append(attrs, attribute.String("package_name", v))
	}
	if v := firstPathParam(ctx, "packageversion", "version"); v != "" {
		attrs = append(attrs, attribute.String("package_version", v))
	}
	if v := firstPathParam(ctx, "filename"); v != "" {
		attrs = append(attrs, attribute.String("package_filename", v))
	}
	if ctx.Doer != nil {
		attrs = append(attrs, attribute.Int64("actor_id", ctx.Doer.ID), attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin))
	} else {
		attrs = append(attrs, attribute.Int64("actor_id", 0), attribute.Bool("actor_is_admin", false))
	}
	_, span := tracer.Start(ctx, name, trace.WithAttributes(attrs...)) // logika: ignore[dynamic-span-name] -- registered helper: each caller passes its event name as a literal
	op := &PackageOp{ctx: ctx, span: span}
	ctx.SetContextValue(packageOpKey, op)
	return op
}

func firstPathParam(ctx *context.Context, names ...string) string {
	for _, name := range names {
		if v := ctx.PathParam(name); v != "" {
			return v
		}
	}
	return ""
}

func currentPackageOp(ctx *context.Context) *PackageOp {
	op, _ := ctx.GetContextValue(packageOpKey).(*PackageOp)
	return op
}

// SetPackageAttrs adds values to the current handler's span, if any.
func SetPackageAttrs(ctx *context.Context, attrs ...attribute.KeyValue) {
	if op := currentPackageOp(ctx); op != nil {
		op.span.SetAttributes(attrs...)
	}
}

// PackageOutcome names how the current handler's unit of work ended; once failed, it stays failed.
func PackageOutcome(ctx *context.Context, outcome string) {
	if op := currentPackageOp(ctx); op != nil && op.err == nil {
		op.outcome = outcome
	}
}

// reportPackageError labels the current unit of work from an error answer: a failure when it is ours, else a refusal by its kind.
func reportPackageError(ctx *context.Context, status int, errObj any, message string) {
	op := currentPackageOp(ctx)
	if op == nil {
		return
	}
	err, _ := errObj.(error)
	if err == nil {
		err = errors.New(message)
	}
	op.span.SetAttributes(attribute.String("refusal_message", util.EllipsisDisplayString(message, 200)))
	switch {
	case status >= http.StatusInternalServerError:
		op.err = err
		op.outcome = "failed"
	case op.outcome != "":
	case errors.Is(err, packages_service.ErrQuotaTypeSize):
		op.outcome = "refused_quota_type_size"
	case errors.Is(err, packages_service.ErrQuotaTotalSize):
		op.outcome = "refused_quota_total_size"
	case errors.Is(err, packages_service.ErrQuotaTotalCount):
		op.outcome = "refused_quota_count"
	case errors.Is(err, util.ErrAlreadyExist):
		op.outcome = "refused_duplicate"
	case status == http.StatusNotFound:
		op.outcome = "not_found"
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		op.outcome = "refused_access"
	default:
		op.outcome = "refused_invalid"
	}
}

// End closes the span; an answer of 5xx fails it even where the handler wrote it without apiError.
func (o *PackageOp) End() {
	if o.ctx.GetContextValue(packageOpKey) == o {
		o.ctx.SetContextValue(packageOpKey, nil)
	}
	status := o.ctx.Resp.WrittenStatus()
	if o.err == nil && status >= http.StatusInternalServerError {
		o.err = fmt.Errorf("answered HTTP %d", status)
		o.outcome = "failed"
	}
	if o.err != nil {
		o.span.RecordError(o.err)
		o.span.SetStatus(codes.Error, o.err.Error())
	}
	if o.outcome == "" {
		switch {
		case status == http.StatusNotFound:
			o.outcome = "not_found"
		case status == http.StatusUnauthorized || status == http.StatusForbidden:
			o.outcome = "refused_access"
		case status >= http.StatusBadRequest:
			o.outcome = "refused_invalid"
		default:
			o.outcome = "done"
		}
	}
	if o.filesCounted {
		o.span.SetAttributes(attribute.Int("package_files_matched", o.filesMatched), attribute.Int("package_files_deleted", o.filesDeleted), attribute.Int("package_files_left", o.filesLeft))
	}
	o.span.SetAttributes(attribute.String("outcome", o.outcome), attribute.Int("package_http_status", status))
	o.span.End()
}

// LogPackageLookup records what the handler's lookup searched for and how many candidates it found; the last lookup wins.
func LogPackageLookup(ctx *context.Context, ownerID, versionID int64, key, filename string, found int) {
	attrs := []attribute.KeyValue{attribute.Int("package_lookup_found", found)}
	if ownerID != 0 {
		attrs = append(attrs, attribute.Int64("package_lookup_owner_id", ownerID))
	}
	if versionID != 0 {
		attrs = append(attrs, attribute.Int64("package_lookup_version_id", versionID))
	}
	if key != "" {
		attrs = append(attrs, attribute.String("package_lookup_key", util.EllipsisDisplayString(key, 200)))
	}
	if filename != "" {
		attrs = append(attrs, attribute.String("package_lookup_filename", filename))
	}
	SetPackageAttrs(ctx, attrs...)
}

// LogPackageSearch records a registry search: its scope, the paging asked for and given, and how many it listed of how many matched.
func LogPackageSearch(ctx *context.Context, ownerID int64, query string, skip, take, listed int, total int64) {
	SetPackageAttrs(ctx,
		attribute.Int64("package_lookup_owner_id", ownerID),
		attribute.Int("search_keyword_length", len(query)),
		attribute.Int("package_search_skip", skip),
		attribute.Int("package_search_take", take),
		attribute.Int("package_search_take_max", setting.API.MaxResponseItems),
		attribute.Int("search_hits", listed),
		attribute.Int64("search_total", total),
	)
}

// LogFilesDeleted adds to the handler's count of files a delete matched and deleted, and of those deleted still stored, by a lookup of its own.
func LogFilesDeleted(ctx *context.Context, matched int, deleted []*packages_model.PackageFile) {
	op := currentPackageOp(ctx)
	if op == nil {
		return
	}
	left := 0
	for _, pf := range deleted {
		_, err := packages_model.GetFileForVersionByID(ctx, pf.VersionID, pf.ID)
		if err == nil {
			left++
		} else if !errors.Is(err, util.ErrNotExist) {
			return // unknown, so not counted
		}
	}
	op.filesCounted = true
	op.filesMatched += matched
	op.filesDeleted += len(deleted)
	op.filesLeft += left
}

// TypeSizeLimit is the configured per-file size limit of a package type in bytes, -1 when unlimited.
func TypeSizeLimit(t packages_model.Type) int64 {
	p := &setting.Packages
	switch t {
	case packages_model.TypeAlpine:
		return p.LimitSizeAlpine
	case packages_model.TypeArch:
		return p.LimitSizeArch
	case packages_model.TypeCargo:
		return p.LimitSizeCargo
	case packages_model.TypeChef:
		return p.LimitSizeChef
	case packages_model.TypeComposer:
		return p.LimitSizeComposer
	case packages_model.TypeConan:
		return p.LimitSizeConan
	case packages_model.TypeConda:
		return p.LimitSizeConda
	case packages_model.TypeContainer:
		return p.LimitSizeContainer
	case packages_model.TypeCran:
		return p.LimitSizeCran
	case packages_model.TypeDebian:
		return p.LimitSizeDebian
	case packages_model.TypeGeneric:
		return p.LimitSizeGeneric
	case packages_model.TypeGo:
		return p.LimitSizeGo
	case packages_model.TypeHelm:
		return p.LimitSizeHelm
	case packages_model.TypeMaven:
		return p.LimitSizeMaven
	case packages_model.TypeNpm:
		return p.LimitSizeNpm
	case packages_model.TypeNuGet:
		return p.LimitSizeNuGet
	case packages_model.TypePub:
		return p.LimitSizePub
	case packages_model.TypePyPI:
		return p.LimitSizePyPI
	case packages_model.TypeRpm:
		return p.LimitSizeRpm
	case packages_model.TypeRubyGems:
		return p.LimitSizeRubyGems
	case packages_model.TypeSwift:
		return p.LimitSizeSwift
	case packages_model.TypeTerraformState:
		return p.LimitSizeTerraformState
	case packages_model.TypeVagrant:
		return p.LimitSizeVagrant
	}
	return -1
}

// LogVersionRemaining counts, after a delete, whether the named version is still stored, by a lookup of its own.
func LogVersionRemaining(ctx *context.Context, ownerID int64, packageType packages_model.Type, name, version string) {
	_, err := packages_model.GetVersionByNameAndVersion(ctx, ownerID, packageType, name, version)
	logVersionRemaining(ctx, err)
}

// LogVersionRemainingByID is LogVersionRemaining for a version known by its id.
func LogVersionRemainingByID(ctx *context.Context, versionID int64) {
	_, err := packages_model.GetVersionByID(ctx, versionID)
	logVersionRemaining(ctx, err)
}

func logVersionRemaining(ctx *context.Context, err error) {
	switch {
	case err == nil:
		SetPackageAttrs(ctx, attribute.Int("package_version_rows_left", 1))
	case errors.Is(err, util.ErrNotExist):
		SetPackageAttrs(ctx, attribute.Int("package_version_rows_left", 0))
	}
}
