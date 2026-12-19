// Copyright 2018 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"net/http"
	"strings"

	"gitea.dev/models/db"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/modules/log"
	"gitea.dev/routers/web/repo/repotrace"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
)

// TopicsPost response for creating repository
func TopicsPost(ctx *context.Context) {
	span := repotrace.StartSettingWrite(ctx, "topics")
	defer span.End()

	if ctx.Doer == nil {
		span.Refuse("unauthenticated")
		ctx.JSON(http.StatusForbidden, map[string]any{
			"message": "Only owners could change the topics.",
		})
		return
	}

	topics := make([]string, 0)
	topicsStr := ctx.FormTrim("topics")
	if len(topicsStr) > 0 {
		topics = strings.Split(topicsStr, ",")
	}

	validTopics, invalidTopics := repo_model.SanitizeAndValidateTopics(topics)
	span.Span.SetAttributes(
		attribute.Int("topics_requested", len(topics)),
		attribute.Int("topics_valid", len(validTopics)),
		attribute.Int("topics_invalid", len(invalidTopics)),
	)

	if len(validTopics) > 25 {
		span.Refuse("too_many_topics")
		ctx.JSON(http.StatusUnprocessableEntity, map[string]any{
			"invalidTopics": nil,
			"message":       ctx.Tr("repo.topic.count_prompt"),
		})
		return
	}

	if len(invalidTopics) > 0 {
		span.Refuse("invalid_topics")
		ctx.JSON(http.StatusUnprocessableEntity, map[string]any{
			"invalidTopics": invalidTopics,
			"message":       ctx.Tr("repo.topic.format_prompt"),
		})
		return
	}

	err := repo_model.SaveTopics(ctx, ctx.Repo.Repository.ID, validTopics...)
	if err == nil {
		var rows int64
		rows, err = db.GetEngine(ctx).Table("repo_topic").Where("repo_id = ?", ctx.Repo.Repository.ID).Count()
		span.Span.SetAttributes(attribute.Int64("repo_topic_rows_after", rows))
	}
	if err != nil {
		span.Fail(err)
		log.Error("SaveTopics failed: %v", err)
		ctx.JSON(http.StatusInternalServerError, map[string]any{
			"message": "Save topics failed.",
		})
		return
	}

	ctx.JSON(http.StatusOK, map[string]any{
		"status": "ok",
	})
}
