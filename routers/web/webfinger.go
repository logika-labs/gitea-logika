// Copyright 2022 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package web

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	user_model "gitea.dev/models/user"
	"gitea.dev/modules/log"
	"gitea.dev/modules/setting"
	"gitea.dev/routers/web/webop"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
)

// https://datatracker.ietf.org/doc/html/draft-ietf-appsawg-webfinger-14#section-4.4

type webfingerJRD struct {
	Subject    string           `json:"subject,omitempty"`
	Aliases    []string         `json:"aliases,omitempty"`
	Properties map[string]any   `json:"properties,omitempty"`
	Links      []*webfingerLink `json:"links,omitempty"`
}

type webfingerLink struct {
	Rel        string            `json:"rel,omitempty"`
	Type       string            `json:"type,omitempty"`
	Href       string            `json:"href,omitempty"`
	Titles     map[string]string `json:"titles,omitempty"`
	Properties map[string]any    `json:"properties,omitempty"`
}

// WebfingerQuery returns information about a resource
// https://datatracker.ietf.org/doc/html/rfc7565
func WebfingerQuery(ctx *context.Context) {
	appURL, _ := url.Parse(setting.AppURL)
	op := webop.StartWebOp(ctx, "web_webfinger_query",
		attribute.Bool("is_signed_in", ctx.Doer != nil),
		attribute.String("app_url_host", appURL.Host),
	)
	defer op.End()
	if ctx.Doer != nil {
		op.SetWebAttrs(attribute.Int64("actor_id", ctx.Doer.ID))
	}

	resource, err := url.Parse(ctx.FormTrim("resource"))
	if err != nil {
		op.Outcome("refused_bad_resource")
		ctx.HTTPError(http.StatusBadRequest)
		return
	}
	op.SetWebAttrs(attribute.String("webfinger_scheme", resource.Scheme))

	var u *user_model.User

	switch resource.Scheme {
	case "acct":
		// allow only the current host
		parts := strings.SplitN(resource.Opaque, "@", 2)
		if len(parts) != 2 {
			op.Outcome("refused_bad_resource")
			ctx.HTTPError(http.StatusBadRequest)
			return
		}
		op.SetWebAttrs(attribute.String("webfinger_acct_host", parts[1]))
		if parts[1] != appURL.Host {
			op.Outcome("refused_other_host")
			ctx.HTTPError(http.StatusBadRequest)
			return
		}

		u, err = user_model.GetUserByName(ctx, parts[0])
	case "mailto":
		u, err = user_model.GetUserByEmail(ctx, resource.Opaque)
		if u != nil {
			op.SetWebAttrs(attribute.Int64("user_id", u.ID), attribute.Bool("user_keep_email_private", u.KeepEmailPrivate))
		}
		if u != nil && u.KeepEmailPrivate {
			err = user_model.ErrUserNotExist{}
		}
	default:
		op.Outcome("refused_bad_resource")
		ctx.HTTPError(http.StatusBadRequest)
		return
	}
	if err != nil {
		if user_model.IsErrUserNotExist(err) {
			op.Outcome("refused_not_found")
			ctx.HTTPError(http.StatusNotFound)
		} else {
			op.Fail(err)
			log.Error("Error getting user: %s Error: %v", resource.Opaque, err)
			ctx.HTTPError(http.StatusInternalServerError)
		}
		return
	}
	op.SetWebAttrs(attribute.Int64("user_id", u.ID), attribute.String("user_visibility", u.Visibility.String()), attribute.Bool("user_keep_email_private", u.KeepEmailPrivate))

	if !user_model.IsUserVisibleToViewer(ctx, u, ctx.Doer) {
		op.Outcome("refused_not_visible")
		ctx.HTTPError(http.StatusNotFound)
		return
	}

	aliases := []string{
		u.HTMLURL(ctx),
		appURL.String() + "api/v1/activitypub/user-id/" + strconv.FormatInt(u.ID, 10),
	}
	if !u.KeepEmailPrivate {
		aliases = append(aliases, "mailto:"+u.Email)
	}
	op.SetWebAttrs(attribute.Bool("webfinger_email_disclosed", slices.ContainsFunc(aliases, func(a string) bool { return strings.HasPrefix(a, "mailto:") })))
	op.Outcome("disclosed")

	links := []*webfingerLink{
		{
			Rel:  "http://webfinger.net/rel/profile-page",
			Type: "text/html",
			Href: u.HTMLURL(ctx),
		},
		{
			Rel:  "http://webfinger.net/rel/avatar",
			Href: u.AvatarLink(ctx),
		},
		{
			Rel:  "self",
			Type: "application/activity+json",
			Href: appURL.String() + "api/v1/activitypub/user-id/" + strconv.FormatInt(u.ID, 10),
		},
		{
			Rel:  "http://openid.net/specs/connect/1.0/issuer",
			Href: appURL.String(),
		},
	}

	ctx.Resp.Header().Add("Access-Control-Allow-Origin", "*")
	ctx.JSON(http.StatusOK, &webfingerJRD{
		Subject: fmt.Sprintf("acct:%s@%s", url.QueryEscape(u.Name), appURL.Host),
		Aliases: aliases,
		Links:   links,
	})
}
