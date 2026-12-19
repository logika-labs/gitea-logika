// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package admin

import (
	"net/http"

	packages_model "gitea.dev/models/packages"
	"gitea.dev/modules/optional"
	api "gitea.dev/modules/structs"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/context"
	"gitea.dev/services/convert"

	"go.opentelemetry.io/otel/attribute"
)

// ListPackages lists every package version on the instance.
func ListPackages(ctx *context.APIContext) {
	// swagger:operation GET /admin/packages admin adminListPackages
	// ---
	// summary: List all packages
	// produces:
	// - application/json
	// parameters:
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
	//   "403":
	//     "$ref": "#/responses/forbidden"
	span := utils.StartAPISpan(ctx, "api_read", attribute.String("api_operation", "admin.ListPackages"))
	defer span.End()

	listOptions := utils.GetListOptions(ctx)

	apiPackages, repoShown, count, err := searchPackages(ctx, &packages_model.PackageSearchOptions{
		Type:       packages_model.Type(ctx.FormTrim("type")),
		Name:       packages_model.SearchValue{Value: ctx.FormTrim("q")},
		IsInternal: optional.Some(false),
		Paginator:  &listOptions,
	})
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	outside := 0
	for _, p := range apiPackages {
		if typ := ctx.FormTrim("type"); typ != "" && p.Type != typ {
			outside++
		}
	}
	utils.LogListed(ctx, "admin.ListPackages", listOptions, len(apiPackages), count, append(repoShown,
		attribute.String("package_type_filter", ctx.FormTrim("type")), attribute.Int64("list_keyword_length", int64(len(ctx.FormTrim("q")))),
		attribute.Int64("listed_outside_filter", int64(outside)), attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin))...)
	ctx.SetLinkHeader(count, listOptions.PageSize)
	ctx.SetTotalCountHeader(count)
	ctx.JSON(http.StatusOK, apiPackages)
}

func searchPackages(ctx *context.APIContext, opts *packages_model.PackageSearchOptions) ([]*api.Package, []attribute.KeyValue, int64, error) {
	pvs, count, err := packages_model.SearchVersions(ctx, opts)
	if err != nil {
		return nil, nil, 0, err
	}

	pds, err := packages_model.GetPackageDescriptors(ctx, pvs)
	if err != nil {
		return nil, nil, 0, err
	}

	apiPackages := make([]*api.Package, 0, len(pds))
	var linked, shown int64
	for _, pd := range pds {
		apiPackage, err := convert.ToPackage(ctx, pd, ctx.Doer)
		if err != nil {
			return nil, nil, 0, err
		}
		apiPackages = append(apiPackages, apiPackage)
		if pd.Repository != nil {
			linked++
			if apiPackage.Repository != nil {
				shown++
			}
		}
	}

	return apiPackages, []attribute.KeyValue{attribute.Int64("listed_repo_linked", linked), attribute.Int64("listed_repo_shown", shown)}, count, nil
}
