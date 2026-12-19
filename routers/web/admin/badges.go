// Copyright 2026 The Gitea Authors.
// SPDX-License-Identifier: MIT

package admin

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"gitea.dev/models/db"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/log"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/templates"
	"gitea.dev/modules/util"
	"gitea.dev/modules/web"
	"gitea.dev/routers/web/webop"
	"gitea.dev/services/context"
	"gitea.dev/services/forms"

	"go.opentelemetry.io/otel/attribute"
)

const (
	tplBadges     templates.TplName = "admin/badge/list"
	tplBadgeNew   templates.TplName = "admin/badge/new"
	tplBadgeView  templates.TplName = "admin/badge/view"
	tplBadgeEdit  templates.TplName = "admin/badge/edit"
	tplBadgeUsers templates.TplName = "admin/badge/users"
)

// BadgeSearchDefaultAdminSort is the default sort type for admin view
const BadgeSearchDefaultAdminSort = "oldest"

// Badges show all the badges
func Badges(ctx *context.Context) {
	ctx.Data["Title"] = ctx.Tr("admin.badges")
	ctx.Data["PageIsAdminBadges"] = true

	RenderBadgeSearch(ctx, &user_model.SearchBadgeOptions{
		ListOptions: db.ListOptions{
			Page:     max(ctx.FormInt("page"), 1),
			PageSize: setting.UI.Admin.UserPagingNum,
		},
	}, tplBadges)
}

// NewBadge render adding a new badge
func NewBadge(ctx *context.Context) {
	ctx.Data["Title"] = ctx.Tr("admin.badges.new_badge")
	ctx.Data["PageIsAdminBadges"] = true

	ctx.HTML(http.StatusOK, tplBadgeNew)
}

// NewBadgePost response for adding a new badge
func NewBadgePost(ctx *context.Context) {
	form := web.GetForm[*forms.AdminCreateBadgeForm](ctx)
	op := startBadgeOp(ctx, "create", form.Slug)
	defer op.End()

	if ctx.HasError() {
		op.Outcome("refused_form_invalid")
		ctx.JSONError(ctx.GetErrMsg())
		return
	}

	b := &user_model.Badge{
		Slug:        form.Slug,
		Description: form.Description,
		ImageURL:    form.ImageURL,
	}
	op.SetWebAttrs(attribute.String("badge_image_url_requested", form.ImageURL), attribute.Int64("badge_description_length_requested", int64(len(form.Description))))

	if err := user_model.CreateBadge(ctx, b); err != nil {
		if errors.Is(err, util.ErrAlreadyExist) {
			op.Outcome("refused_slug_taken")
			ctx.JSONError(ctx.Tr("admin.badges.slug_been_taken"))
		} else {
			op.Fail(err)
			ctx.ServerError("CreateBadge", err)
		}
		return
	}
	logBadgeAfter(ctx, op, form.Slug)
	op.Outcome("done")

	log.Trace("Badge created by admin (%s): %s", ctx.Doer.Name, b.Slug)

	ctx.Flash.Success(ctx.Tr("admin.badges.new_success", b.Slug))
	ctx.JSONRedirect(setting.AppSubURL + "/-/admin/badges/slug/" + url.PathEscape(b.Slug))
}

func prepareBadgeInfo(ctx *context.Context) *user_model.Badge {
	b, err := user_model.GetBadge(ctx, ctx.PathParam("badge_slug"))
	if err != nil {
		if errors.Is(err, util.ErrNotExist) {
			ctx.Redirect(setting.AppSubURL + "/-/admin/badges")
		} else {
			ctx.ServerError("GetBadge", err)
		}
		return nil
	}
	ctx.Data["Badge"] = b
	return b
}

func ViewBadge(ctx *context.Context) {
	ctx.Data["Title"] = ctx.Tr("admin.badges.details")
	ctx.Data["PageIsAdminBadges"] = true

	badge := prepareBadgeInfo(ctx)
	if ctx.Written() {
		return
	}

	opts := &user_model.GetBadgeUsersOptions{
		ListOptions: db.ListOptions{
			Page:     1,
			PageSize: setting.UI.Admin.UserPagingNum,
		},
		BadgeSlug: badge.Slug,
	}
	users, count, err := user_model.GetBadgeUsers(ctx, opts)
	if err != nil {
		ctx.ServerError("GetBadgeUsers", err)
		return
	}
	ctx.Data["Users"] = users
	ctx.Data["UsersTotal"] = int(count)

	ctx.HTML(http.StatusOK, tplBadgeView)
}

// EditBadge show editing badge page
func EditBadge(ctx *context.Context) {
	ctx.Data["Title"] = ctx.Tr("admin.badges.edit_badge")
	ctx.Data["PageIsAdminBadges"] = true
	prepareBadgeInfo(ctx)
	if ctx.Written() {
		return
	}

	ctx.HTML(http.StatusOK, tplBadgeEdit)
}

// EditBadgePost response for editing badge
func EditBadgePost(ctx *context.Context) {
	op := startBadgeOp(ctx, "edit", ctx.PathParam("badge_slug"))
	defer op.End()
	b := prepareBadgeInfo(ctx)
	if ctx.Written() {
		op.Outcome("refused_not_found") // a lookup error answers 500, which fails the span instead
		return
	}

	form := web.GetForm[*forms.AdminEditBadgeForm](ctx)
	op.SetWebAttrs(attribute.Int64("badge_id", b.ID), attribute.String("badge_image_url_requested", form.ImageURL), attribute.Int64("badge_description_length_requested", int64(len(form.Description))))
	if ctx.HasError() {
		op.Outcome("refused_form_invalid")
		ctx.JSONError(ctx.GetErrMsg())
		return
	}

	b.ImageURL = form.ImageURL
	b.Description = form.Description

	if err := user_model.UpdateBadge(ctx, b); err != nil {
		op.Fail(err)
		ctx.ServerError("UpdateBadge", err)
		return
	}
	logBadgeAfter(ctx, op, b.Slug)
	op.Outcome("done")

	log.Trace("Badge updated by admin (%s): %s", ctx.Doer.Name, b.Slug)

	ctx.Flash.Success(ctx.Tr("admin.badges.update_success"))
	ctx.JSONRedirect(setting.AppSubURL + "/-/admin/badges/slug/" + url.PathEscape(ctx.PathParam("badge_slug")))
}

// DeleteBadge response for deleting a badge
func DeleteBadge(ctx *context.Context) {
	op := startBadgeOp(ctx, "delete", ctx.PathParam("badge_slug"))
	defer op.End()
	b, err := user_model.GetBadge(ctx, ctx.PathParam("badge_slug"))
	if err != nil {
		if errors.Is(err, util.ErrNotExist) {
			op.Outcome("refused_not_found") // ServerError answers 404 for it
		} else {
			op.Fail(err)
		}
		ctx.ServerError("GetBadge", err)
		return
	}
	op.SetWebAttrs(attribute.Int64("badge_id", b.ID))

	if err = user_model.DeleteBadge(ctx, b); err != nil {
		op.Fail(err)
		ctx.ServerError("DeleteBadge", err)
		return
	}
	logBadgeAfter(ctx, op, b.Slug)

	log.Trace("Badge deleted by admin (%s): %s", ctx.Doer.Name, b.Slug)
	op.Outcome("done")

	ctx.Flash.Success(ctx.Tr("admin.badges.deletion_success"))
	ctx.Redirect(setting.AppSubURL + "/-/admin/badges")
}

func BadgeUsers(ctx *context.Context) {
	ctx.Data["Title"] = ctx.Tr("admin.badges.users_with_badge", ctx.PathParam("badge_slug"))
	ctx.Data["PageIsAdminBadges"] = true

	page := max(ctx.FormInt("page"), 1)

	badge := &user_model.Badge{Slug: ctx.PathParam("badge_slug")}
	opts := &user_model.GetBadgeUsersOptions{
		ListOptions: db.ListOptions{
			Page:     page,
			PageSize: setting.UI.Admin.UserPagingNum,
		},
		BadgeSlug: badge.Slug,
	}
	users, count, err := user_model.GetBadgeUsers(ctx, opts)
	if err != nil {
		ctx.ServerError("GetBadgeUsers", err)
		return
	}

	ctx.Data["Users"] = users
	ctx.Data["Total"] = count
	ctx.Data["Page"] = context.NewPagerBuilder(ctx).TotalCount(count).PerPageLimit(setting.UI.Admin.UserPagingNum).CurPage(page).Build()

	ctx.HTML(http.StatusOK, tplBadgeUsers)
}

// BadgeUsersPost response for actions for user badges
func BadgeUsersPost(ctx *context.Context) {
	name := strings.ToLower(ctx.FormString("user"))
	slug := ctx.PathParam("badge_slug")
	op := startBadgeOp(ctx, "user_add", slug)
	defer op.End()

	u, err := user_model.GetUserByName(ctx, name)
	if err != nil {
		if user_model.IsErrUserNotExist(err) {
			op.Outcome("refused_user_not_found")
			ctx.Flash.Error(ctx.Tr("form.user_not_exist"))
			ctx.Redirect(setting.AppSubURL + ctx.Req.URL.EscapedPath())
		} else {
			op.Fail(err)
			ctx.ServerError("GetUserByName", err)
		}
		return
	}
	op.SetWebAttrs(attribute.Int64("user_id", u.ID))
	logUserHasBadge(ctx, op, u, slug, "user_has_badge_before")

	if err = user_model.AddUserBadge(ctx, u, &user_model.Badge{Slug: slug}); err != nil {
		if errors.Is(err, util.ErrNotExist) {
			op.Outcome("refused_badge_not_found")
			ctx.Flash.Error(ctx.Tr("admin.badges.not_found"))
			ctx.Redirect(setting.AppSubURL + ctx.Req.URL.EscapedPath())
		} else if errors.Is(err, util.ErrAlreadyExist) {
			op.Outcome("refused_already_has")
			ctx.Flash.Error(ctx.Tr("admin.badges.user_already_has"))
			ctx.Redirect(setting.AppSubURL + ctx.Req.URL.EscapedPath())
		} else {
			op.Fail(err)
			ctx.ServerError("AddUserBadge", err)
		}
		return
	}
	logUserHasBadge(ctx, op, u, slug, "user_has_badge_after")
	op.Outcome("done")

	ctx.Flash.Success(ctx.Tr("admin.badges.user_add_success"))
	ctx.Redirect(setting.AppSubURL + ctx.Req.URL.EscapedPath())
}

// DeleteBadgeUser delete a badge from a user
func DeleteBadgeUser(ctx *context.Context) {
	slug := ctx.PathParam("badge_slug")
	badgeUsersURL := setting.AppSubURL + "/-/admin/badges/slug/" + url.PathEscape(slug) + "/users"
	op := startBadgeOp(ctx, "user_remove", slug)
	defer op.End()
	op.SetWebAttrs(attribute.Int64("user_id", ctx.FormInt64("id")))

	user, err := user_model.GetUserByID(ctx, ctx.FormInt64("id"))
	if err != nil {
		if user_model.IsErrUserNotExist(err) {
			op.Outcome("refused_user_not_found")
			ctx.Flash.Error(ctx.Tr("form.user_not_exist"))
			ctx.JSONRedirect(badgeUsersURL)
			return
		} else {
			op.Fail(err)
			ctx.ServerError("GetUserByID", err)
			return
		}
	}
	logUserHasBadge(ctx, op, user, slug, "user_has_badge_before")
	if err := user_model.RemoveUserBadge(ctx, user, &user_model.Badge{Slug: slug}); err == nil {
		logUserHasBadge(ctx, op, user, slug, "user_has_badge_after")
		op.Outcome("done")
		ctx.Flash.Success(ctx.Tr("admin.badges.user_remove_success"))
	} else {
		op.Fail(err)
		ctx.ServerError("RemoveUserBadge", err)
		return
	}

	ctx.JSONRedirect(badgeUsersURL)
}

func RenderBadgeSearch(ctx *context.Context, opts *user_model.SearchBadgeOptions, tplName templates.TplName) {
	var (
		badges  []*user_model.Badge
		count   int64
		err     error
		orderBy db.SearchOrderBy
	)

	sortOrder := ctx.FormString("sort")
	if sortOrder == "" {
		sortOrder = BadgeSearchDefaultAdminSort
	}
	ctx.Data["SortType"] = sortOrder

	switch sortOrder {
	case "newest":
		orderBy = "`badge`.id DESC"
	case "oldest":
		orderBy = "`badge`.id ASC"
	case "reversealphabetically":
		orderBy = "`badge`.slug DESC"
	case "alphabetically":
		orderBy = "`badge`.slug ASC"
	default:
		// In case the sort type is invalid, keep admin default sorting.
		ctx.Data["SortType"] = "oldest"
		orderBy = "`badge`.id ASC"
	}

	opts.Keyword = ctx.FormTrim("q")
	opts.OrderBy = orderBy
	if len(opts.Keyword) == 0 || isKeywordValid(opts.Keyword) {
		badges, count, err = user_model.SearchBadges(ctx, opts)
		if err != nil {
			ctx.ServerError("SearchBadges", err)
			return
		}
	}

	ctx.Data["Keyword"] = opts.Keyword
	ctx.Data["Total"] = count
	ctx.Data["Badges"] = badges

	pager := context.NewPagerBuilder(ctx).TotalCount(count).PerPageLimit(opts.PageSize).CurPage(opts.Page).Build()
	ctx.Data["Page"] = pager

	ctx.HTML(http.StatusOK, tplName)
}

func startBadgeOp(ctx *context.Context, action, slug string) *webop.Op {
	return webop.StartWebOp(ctx, "web_admin_badge_write",
		attribute.String("badge_action", action),
		attribute.Int64("actor_id", ctx.Doer.ID),
		attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin),
		attribute.String("badge_slug_requested", slug),
	)
}

// logBadgeAfter reads the badge back by its slug: what a create or edit stored, or whether a delete left it.
func logBadgeAfter(ctx *context.Context, op *webop.Op, slug string) {
	b, err := user_model.GetBadge(ctx, slug)
	switch {
	case errors.Is(err, util.ErrNotExist):
		op.SetWebAttrs(attribute.Bool("badge_exists_after", false))
	case err != nil:
		op.Error(err)
	default:
		op.SetWebAttrs(attribute.Bool("badge_exists_after", true), attribute.Int64("badge_id", b.ID),
			attribute.String("badge_slug_after", b.Slug), attribute.String("badge_image_url_after", b.ImageURL),
			attribute.Int64("badge_description_length_after", int64(len(b.Description))))
	}
}

func logUserHasBadge(ctx *context.Context, op *webop.Op, u *user_model.User, slug, key string) {
	badges, _, err := user_model.GetUserBadges(ctx, u)
	if err != nil {
		op.Error(err)
		return
	}
	has := slices.ContainsFunc(badges, func(b *user_model.Badge) bool { return b.Slug == slug })
	op.SetWebAttrs(attribute.Bool(key, has))
}
