// Copyright 2021 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package packages

import (
	"errors"
	"net/http"

	"gitea.dev/models/db"
	"gitea.dev/models/packages"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/modules/optional"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/util"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/context"
	"gitea.dev/services/convert"
	packages_service "gitea.dev/services/packages"

	"go.opentelemetry.io/otel/attribute"
)

// ListPackages gets all packages of an owner
func ListPackages(ctx *context.APIContext) {
	// swagger:operation GET /packages/{owner} package listPackages
	// ---
	// summary: Gets all packages of an owner
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the packages
	//   type: string
	//   required: true
	// - name: page
	//   in: query
	//   description: page number of results to return (1-based)
	//   type: integer
	// - name: limit
	//   in: query
	//   description: page size of results
	//   type: integer
	// - name: type
	//   in: query
	//   description: package type filter
	//   type: string
	//   enum: [alpine, cargo, chef, composer, conan, conda, container, cran, debian, generic, go, helm, maven, npm, nuget, pub, pypi, rpm, rubygems, swift, terraform, vagrant]
	// - name: q
	//   in: query
	//   description: name filter
	//   type: string
	// responses:
	//   "200":
	//     "$ref": "#/responses/PackageList"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_read", attribute.String("api_operation", "packages.ListPackages"))
	defer span.End()

	listOptions := utils.GetListOptions(ctx)

	apiPackages, repoShown, count, err := searchPackages(ctx, &packages.PackageSearchOptions{
		OwnerID:    ctx.Package.Owner.ID,
		Type:       packages.Type(ctx.FormTrim("type")),
		Name:       packages.SearchValue{Value: ctx.FormTrim("q")},
		IsInternal: optional.Some(false),
		Paginator:  &listOptions,
	})
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	logPackagesListed(ctx, "packages.ListPackages", listOptions, apiPackages, count, ctx.FormTrim("type"), "", repoShown...)

	ctx.SetLinkHeader(count, listOptions.PageSize)
	ctx.SetTotalCountHeader(count)
	ctx.JSON(http.StatusOK, apiPackages)
}

// GetPackage gets a package
func GetPackage(ctx *context.APIContext) {
	// swagger:operation GET /packages/{owner}/{type}/{name}/{version} package getPackage
	// ---
	// summary: Gets a package
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the package
	//   type: string
	//   required: true
	// - name: type
	//   in: path
	//   description: type of the package
	//   type: string
	//   required: true
	// - name: name
	//   in: path
	//   description: name of the package
	//   type: string
	//   required: true
	// - name: version
	//   in: path
	//   description: version of the package
	//   type: string
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/Package"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_read", attribute.String("api_operation", "packages.GetPackage"))
	defer span.End()

	apiPackage, err := convert.ToPackage(ctx, ctx.Package.Descriptor, ctx.Doer)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	ctx.JSON(http.StatusOK, apiPackage)
}

// DeletePackage deletes a package
func DeletePackage(ctx *context.APIContext) {
	// swagger:operation DELETE /packages/{owner}/{type}/{name} package deletePackage
	// ---
	// summary: Delete a package
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the package
	//   type: string
	//   required: true
	// - name: type
	//   in: path
	//   description: type of the package
	//   type: string
	//   required: true
	// - name: name
	//   in: path
	//   description: name of the package
	//   type: string
	//   required: true
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_packages_delete_package")
	defer span.End()

	pkg := ctx.Package.Descriptor.Package
	span.LogAPIAttrs(attribute.Int64("owner_id", ctx.Package.Owner.ID), attribute.Int64("package_id", pkg.ID), attribute.Int64("package_owner_id", pkg.OwnerID))
	err := packages_service.RemovePackage(ctx, ctx.Doer, pkg)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	logPackageGone(ctx, span, pkg.ID)
	ctx.Status(http.StatusNoContent)
}

// DeletePackageVersion deletes a package version
func DeletePackageVersion(ctx *context.APIContext) {
	// swagger:operation DELETE /packages/{owner}/{type}/{name}/{version} package deletePackageVersion
	// ---
	// summary: Delete a package version
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the package
	//   type: string
	//   required: true
	// - name: type
	//   in: path
	//   description: type of the package
	//   type: string
	//   required: true
	// - name: name
	//   in: path
	//   description: name of the package
	//   type: string
	//   required: true
	// - name: version
	//   in: path
	//   description: version of the package
	//   type: string
	//   required: true
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_packages_delete_package_version")
	defer span.End()

	pv := ctx.Package.Descriptor.Version
	span.LogAPIAttrs(attribute.Int64("owner_id", ctx.Package.Owner.ID), attribute.Int64("package_version_id", pv.ID),
		attribute.Int64("package_owner_id", ctx.Package.Descriptor.Package.OwnerID))
	err := packages_service.RemovePackageVersion(ctx, ctx.Doer, pv)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	if _, err := packages.GetVersionByID(ctx, pv.ID); err != nil && !errors.Is(err, util.ErrNotExist) {
		span.Fail(err)
	} else {
		span.LogAPIAttrs(attribute.Bool("package_version_exists_after", err == nil))
	}
	ctx.Status(http.StatusNoContent)
}

// ListPackageFiles gets all files of a package
func ListPackageFiles(ctx *context.APIContext) {
	// swagger:operation GET /packages/{owner}/{type}/{name}/{version}/files package listPackageFiles
	// ---
	// summary: Gets all files of a package
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the package
	//   type: string
	//   required: true
	// - name: type
	//   in: path
	//   description: type of the package
	//   type: string
	//   required: true
	// - name: name
	//   in: path
	//   description: name of the package
	//   type: string
	//   required: true
	// - name: version
	//   in: path
	//   description: version of the package
	//   type: string
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/PackageFileList"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_read", attribute.String("api_operation", "packages.ListPackageFiles"))
	defer span.End()

	apiPackageFiles := make([]*api.PackageFile, 0, len(ctx.Package.Descriptor.Files))
	for _, pfd := range ctx.Package.Descriptor.Files {
		apiPackageFiles = append(apiPackageFiles, convert.ToPackageFile(pfd))
	}

	ctx.JSON(http.StatusOK, apiPackageFiles)
}

// ListPackageVersions gets all versions of a package
func ListPackageVersions(ctx *context.APIContext) {
	// swagger:operation GET /packages/{owner}/{type}/{name} package listPackageVersions
	// ---
	// summary: Gets all versions of a package
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the package
	//   type: string
	//   required: true
	// - name: type
	//   in: path
	//   description: type of the package
	//   type: string
	//   required: true
	// - name: name
	//   in: path
	//   description: name of the package
	//   type: string
	//   required: true
	// - name: page
	//   in: query
	//   description: page number of results to return (1-based)
	//   type: integer
	// - name: limit
	//   in: query
	//   description: page size of results
	//   type: integer
	// responses:
	//   "200":
	//     "$ref": "#/responses/PackageList"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_read", attribute.String("api_operation", "packages.ListPackageVersions"))
	defer span.End()

	listOptions := utils.GetListOptions(ctx)

	apiPackages, repoShown, count, err := searchPackages(ctx, &packages.PackageSearchOptions{
		OwnerID:    ctx.Package.Owner.ID,
		Type:       packages.Type(ctx.PathParam("type")),
		Name:       packages.SearchValue{Value: ctx.PathParam("name"), ExactMatch: true},
		IsInternal: optional.Some(false),
		Paginator:  &listOptions,
	})
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	logPackagesListed(ctx, "packages.ListPackageVersions", listOptions, apiPackages, count, ctx.PathParam("type"), ctx.PathParam("name"), repoShown...)

	ctx.SetLinkHeader(count, listOptions.PageSize)
	ctx.SetTotalCountHeader(count)
	ctx.JSON(http.StatusOK, apiPackages)
}

// GetLatestPackageVersion gets the latest version of a package
func GetLatestPackageVersion(ctx *context.APIContext) {
	// swagger:operation GET /packages/{owner}/{type}/{name}/-/latest package getLatestPackageVersion
	// ---
	// summary: Gets the latest version of a package
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the package
	//   type: string
	//   required: true
	// - name: type
	//   in: path
	//   description: type of the package
	//   type: string
	//   required: true
	// - name: name
	//   in: path
	//   description: name of the package
	//   type: string
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/Package"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_read", attribute.String("api_operation", "packages.GetLatestPackageVersion"))
	defer span.End()

	pvs, _, err := packages.SearchLatestVersions(ctx, &packages.PackageSearchOptions{
		OwnerID:    ctx.Package.Owner.ID,
		Type:       packages.Type(ctx.PathParam("type")),
		Name:       packages.SearchValue{Value: ctx.PathParam("name"), ExactMatch: true},
		IsInternal: optional.Some(false),
	})
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	if len(pvs) == 0 {
		ctx.APIErrorNotFound()
		return
	}

	pd, err := packages.GetPackageDescriptor(ctx, pvs[0])
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	apiPackage, err := convert.ToPackage(ctx, pd, ctx.Doer)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	ctx.JSON(http.StatusOK, apiPackage)
}

// LinkPackage sets a repository link for a package
func LinkPackage(ctx *context.APIContext) {
	// swagger:operation POST /packages/{owner}/{type}/{name}/-/link/{repo_name} package linkPackage
	// ---
	// summary: Link a package to a repository
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the package
	//   type: string
	//   required: true
	// - name: type
	//   in: path
	//   description: type of the package
	//   type: string
	//   required: true
	// - name: name
	//   in: path
	//   description: name of the package
	//   type: string
	//   required: true
	// - name: repo_name
	//   in: path
	//   description: name of the repository to link.
	//   type: string
	//   required: true
	// responses:
	//   "201":
	//     "$ref": "#/responses/empty"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_packages_link_package")
	defer span.End()

	pkg, err := packages.GetPackageByName(ctx, ctx.ContextUser.ID, packages.Type(ctx.PathParam("type")), ctx.PathParam("name"))
	if err != nil {
		if errors.Is(err, util.ErrNotExist) {
			ctx.APIError(http.StatusNotFound, err.Error())
		} else {
			ctx.APIErrorInternal(err)
		}
		return
	}

	span.LogAPIAttrs(attribute.Int64("package_id", pkg.ID), attribute.Int64("package_owner_id", pkg.OwnerID), attribute.Int64("package_repo_id_before", pkg.RepoID))
	repo, err := repo_model.GetRepositoryByName(ctx, ctx.ContextUser.ID, ctx.PathParam("repo_name"))
	if err != nil {
		if errors.Is(err, util.ErrNotExist) {
			ctx.APIError(http.StatusNotFound, err.Error())
		} else {
			ctx.APIErrorInternal(err)
		}
		return
	}
	span.LogAPIAttrs(attribute.Int64("repo_id", repo.ID), attribute.Int64("repo_owner_id", repo.OwnerID))

	err = packages_service.LinkToRepository(ctx, pkg, repo, ctx.Doer)
	if err != nil {
		switch {
		case errors.Is(err, util.ErrInvalidArgument):
			ctx.APIError(http.StatusBadRequest, err.Error())
		case errors.Is(err, util.ErrPermissionDenied):
			ctx.APIError(http.StatusForbidden, err.Error())
		default:
			ctx.APIErrorInternal(err)
		}
		return
	}
	logPackageRepoAfter(ctx, span, pkg.ID)
	ctx.Status(http.StatusCreated)
}

// UnlinkPackage sets a repository link for a package
func UnlinkPackage(ctx *context.APIContext) {
	// swagger:operation POST /packages/{owner}/{type}/{name}/-/unlink package unlinkPackage
	// ---
	// summary: Unlink a package from a repository
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the package
	//   type: string
	//   required: true
	// - name: type
	//   in: path
	//   description: type of the package
	//   type: string
	//   required: true
	// - name: name
	//   in: path
	//   description: name of the package
	//   type: string
	//   required: true
	// responses:
	//   "201":
	//     "$ref": "#/responses/empty"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_packages_unlink_package")
	defer span.End()

	pkg, err := packages.GetPackageByName(ctx, ctx.ContextUser.ID, packages.Type(ctx.PathParam("type")), ctx.PathParam("name"))
	if err != nil {
		if errors.Is(err, util.ErrNotExist) {
			ctx.APIError(http.StatusNotFound, err.Error())
		} else {
			ctx.APIErrorInternal(err)
		}
		return
	}

	span.LogAPIAttrs(attribute.Int64("package_id", pkg.ID), attribute.Int64("package_owner_id", pkg.OwnerID), attribute.Int64("package_repo_id_before", pkg.RepoID))
	err = packages_service.UnlinkFromRepository(ctx, pkg, ctx.Doer)
	if err != nil {
		switch {
		case errors.Is(err, util.ErrPermissionDenied):
			ctx.APIError(http.StatusForbidden, err.Error())
		case errors.Is(err, util.ErrInvalidArgument):
			ctx.APIError(http.StatusBadRequest, err.Error())
		default:
			ctx.APIErrorInternal(err)
		}
		return
	}
	logPackageRepoAfter(ctx, span, pkg.ID)
	ctx.Status(http.StatusNoContent)
}

func searchPackages(ctx *context.APIContext, opts *packages.PackageSearchOptions) ([]*api.Package, []attribute.KeyValue, int64, error) {
	pvs, count, err := packages.SearchVersions(ctx, opts)
	if err != nil {
		return nil, nil, 0, err
	}

	pds, err := packages.GetPackageDescriptors(ctx, pvs)
	if err != nil {
		return nil, nil, 0, err
	}

	apiPackages := make([]*api.Package, 0, len(pds))
	var linked, shown, hiddenPublic, shownPrivateAnon int64
	for _, pd := range pds {
		apiPackage, err := convert.ToPackage(ctx, pd, ctx.Doer)
		if err != nil {
			return nil, nil, 0, err
		}
		apiPackages = append(apiPackages, apiPackage)
		if pd.Repository == nil {
			continue
		}
		linked++
		if apiPackage.Repository != nil {
			shown++
			if ctx.Doer == nil && pd.Repository.IsPrivate {
				shownPrivateAnon++
			}
		} else if ctx.Doer != nil && !ctx.Doer.IsRestricted && !pd.Repository.IsPrivate && pd.Owner.Visibility.IsPublic() {
			hiddenPublic++
		}
	}

	return apiPackages, []attribute.KeyValue{
		attribute.Int64("listed_repo_linked", linked), attribute.Int64("listed_repo_shown", shown),
		attribute.Int64("listed_repo_hidden_public", hiddenPublic), attribute.Int64("listed_repo_shown_private_anonymous", shownPrivateAnon),
	}, count, nil
}

// logPackagesListed logs a package list beside the listed packages of another owner, or of another type or name than asked.
func logPackagesListed(ctx *context.APIContext, operation string, listOptions db.ListOptions, list []*api.Package, total int64, typ, name string, attrs ...attribute.KeyValue) {
	foreign, outside := 0, 0
	for _, p := range list {
		if p.Owner == nil || p.Owner.ID != ctx.Package.Owner.ID {
			foreign++
		}
		if (typ != "" && p.Type != typ) || (name != "" && p.Name != name) {
			outside++
		}
	}
	attrs = append(attrs, attribute.Int64("owner_id", ctx.Package.Owner.ID),
		attribute.String("package_type_filter", typ), attribute.Int64("list_keyword_length", int64(len(ctx.FormTrim("q")))),
		attribute.Int64("listed_foreign", int64(foreign)), attribute.Int64("listed_outside_filter", int64(outside)))
	utils.LogListed(ctx, operation, listOptions, len(list), total, attrs...)
}

// logPackageGone counts, apart from the removal, the package and the versions still pointing at it.
func logPackageGone(ctx *context.APIContext, span *utils.APISpan, packageID int64) {
	exists, err := db.GetEngine(ctx).ID(packageID).Exist(new(packages.Package))
	if err != nil {
		span.Fail(err)
		return
	}
	versions, err := db.GetEngine(ctx).Where("package_id = ?", packageID).Count(new(packages.PackageVersion))
	if err != nil {
		span.Fail(err)
		return
	}
	span.LogAPIAttrs(attribute.Bool("package_exists_after", exists), attribute.Int64("package_versions_remaining", versions))
}

// logPackageRepoAfter logs the repository the package is linked to as stored after the change.
func logPackageRepoAfter(ctx *context.APIContext, span *utils.APISpan, packageID int64) {
	stored, err := packages.GetPackageByID(ctx, packageID)
	if err != nil {
		span.Fail(err)
		return
	}
	span.LogAPIAttrs(attribute.Int64("package_repo_id_after", stored.RepoID))
}
