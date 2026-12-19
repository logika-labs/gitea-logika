// Copyright 2021 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package updatechecker

import (
	"context"
	"io"
	"net/http"
	"net/url"

	"gitea.dev/modules/json"
	"gitea.dev/modules/proxy"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/system"
	"gitea.dev/modules/util"

	"github.com/hashicorp/go-version"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("gitea.dev/modules/updatechecker")

// CheckerState stores the remote version from the JSON endpoint
type CheckerState struct {
	LatestVersion string
}

// Name returns the name of the state item for update checker
func (r *CheckerState) Name() string {
	return "update-checker"
}

// GiteaUpdateChecker returns error when new version of Gitea is available
func GiteaUpdateChecker(httpEndpoint string) (err error) {
	ctx, span := tracer.Start(context.Background(), "update_check", trace.WithAttributes(
		attribute.String("update_feed_host", feedHost(httpEndpoint)),
		attribute.String("current_version", setting.AppVer),
	))
	feedStatus, latest := 0, ""
	defer func() {
		span.SetAttributes(
			attribute.Int64("update_feed_status", int64(feedStatus)),
			attribute.String("latest_version", latest),
			attribute.String("outcome", util.Iif(err == nil, "stored", "failed")),
		)
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()
	httpClient := &http.Client{
		Transport: &http.Transport{
			Proxy: proxy.Proxy(),
		},
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, httpEndpoint, nil)
	if err != nil {
		return err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	feedStatus = resp.StatusCode
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}

	type respType struct {
		Latest struct {
			Version string `json:"version"`
		} `json:"latest"`
	}
	respData := respType{}
	err = json.Unmarshal(body, &respData)
	if err != nil {
		return err
	}

	latest = respData.Latest.Version
	return UpdateRemoteVersion(req.Context(), respData.Latest.Version)
}

func feedHost(endpoint string) string {
	if u, err := url.Parse(endpoint); err == nil {
		return u.Host
	}
	return ""
}

// UpdateRemoteVersion updates the latest available version of Gitea
func UpdateRemoteVersion(ctx context.Context, version string) (err error) {
	return system.AppState.Set(ctx, &CheckerState{LatestVersion: version})
}

// GetRemoteVersion returns the current remote version (or currently installed version if fail to fetch from DB)
func GetRemoteVersion(ctx context.Context) string {
	ver, err := getRemoteVersion(ctx)
	if err != nil {
		span := trace.SpanFromContext(ctx)
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	return ver
}

func getRemoteVersion(ctx context.Context) (string, error) {
	item := new(CheckerState)
	if err := system.AppState.Get(ctx, item); err != nil {
		return "", err
	}
	return item.LatestVersion, nil
}

// GetNeedUpdate returns true whether a newer version of Gitea is available
func GetNeedUpdate(ctx context.Context) (needUpdate bool) {
	ctx, span := tracer.Start(ctx, "update_need_check", trace.WithAttributes(
		attribute.String("current_version", setting.AppVer),
	))
	outcome, remoteVerStr := "compared", ""
	defer func() {
		span.SetAttributes(
			attribute.String("latest_version", remoteVerStr),
			attribute.Bool("need_update", needUpdate),
			attribute.String("outcome", outcome),
		)
		span.End()
	}()
	curVer, err := version.NewVersion(setting.AppVer)
	if err != nil {
		// return false to fail silently
		outcome = "skipped_unparsable_current"
		return false
	}
	remoteVerStr, err = getRemoteVersion(ctx)
	if err != nil {
		outcome = "failed"
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return false
	}
	if remoteVerStr == "" {
		// no remote version is known
		outcome = "skipped_no_remote"
		return false
	}
	remoteVer, err := version.NewVersion(remoteVerStr)
	if err != nil {
		// return false to fail silently
		outcome = "skipped_unparsable_remote"
		return false
	}
	return curVer.LessThan(remoteVer)
}
