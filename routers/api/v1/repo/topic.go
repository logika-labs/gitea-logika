// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"net/http"
	"slices"
	"strings"

	"gitea.dev/models/db"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/modules/log"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/web"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/context"
	"gitea.dev/services/convert"

	"go.opentelemetry.io/otel/attribute"
)

// ListTopics returns list of current topics for repo
func ListTopics(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/topics repository repoListTopics
	// ---
	// summary: Get list of topics that a repository has
	// produces:
	//   - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repo
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repo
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
	//     "$ref": "#/responses/TopicNames"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_repo_list_topics")
	defer span.End()

	opts := &repo_model.FindTopicOptions{
		ListOptions: utils.GetListOptions(ctx),
		RepoID:      ctx.Repo.Repository.ID,
	}

	topics, total, err := db.FindAndCount[repo_model.Topic](ctx, opts)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	topicNames := make([]string, len(topics))
	notInRepo := 0
	for i, topic := range topics {
		topicNames[i] = topic.Name
		if !slices.Contains(ctx.Repo.Repository.Topics, topic.Name) {
			notInRepo++
		}
	}
	span.LogAPIAttrs(attribute.Int("list_page", opts.Page), attribute.Int("list_page_size", opts.PageSize),
		attribute.Int("list_items_returned", len(topics)), attribute.Int64("list_total", total),
		attribute.Int("repo_topics_stored", len(ctx.Repo.Repository.Topics)), attribute.Int("topics_not_in_repo_returned", notInRepo))

	ctx.SetTotalCountHeader(total)
	ctx.JSON(http.StatusOK, map[string]any{
		"topics": topicNames,
	})
}

// UpdateTopics updates repo with a new set of topics
func UpdateTopics(ctx *context.APIContext) {
	// swagger:operation PUT /repos/{owner}/{repo}/topics repository repoUpdateTopics
	// ---
	// summary: Replace list of topics for a repository
	// produces:
	//   - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repo
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repo
	//   type: string
	//   required: true
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/RepoTopicOptions"
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "422":
	//     "$ref": "#/responses/invalidTopicsError"
	//   "423":
	//     "$ref": "#/responses/repoArchivedError"
	span := utils.StartAPISpan(ctx, "api_repo_update_topics")
	defer span.End()

	form := web.GetForm[*api.RepoTopicOptions](ctx)
	topicNames := form.Topics
	validTopics, invalidTopics := repo_model.SanitizeAndValidateTopics(topicNames)
	span.LogAPIAttrs(attribute.Int("topics_requested", len(topicNames)), attribute.Int("topics_valid", len(validTopics)),
		attribute.Int("topics_invalid", len(invalidTopics)), attribute.Int("repo_access_mode", int(ctx.Repo.Permission.AccessMode)))

	if len(validTopics) > 25 {
		span.Outcome("refused_too_many_topics")
		ctx.JSON(http.StatusUnprocessableEntity, map[string]any{
			"invalidTopics": nil,
			"message":       "Exceeding maximum number of topics per repo",
		})
		return
	}

	if len(invalidTopics) > 0 {
		span.Outcome("refused_invalid_topic")
		ctx.JSON(http.StatusUnprocessableEntity, map[string]any{
			"invalidTopics": invalidTopics,
			"message":       "Topic names are invalid",
		})
		return
	}

	err := repo_model.SaveTopics(ctx, ctx.Repo.Repository.ID, validTopics...)
	if err != nil {
		log.Error("SaveTopics failed: %v", err)
		ctx.APIErrorInternal(err)
		return
	}
	logTopicsAfter(ctx, span)

	ctx.Status(http.StatusNoContent)
}

// AddTopic adds a topic name to a repo
func AddTopic(ctx *context.APIContext) {
	// swagger:operation PUT /repos/{owner}/{repo}/topics/{topic} repository repoAddTopic
	// ---
	// summary: Add a topic to a repository
	// produces:
	//   - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repo
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repo
	//   type: string
	//   required: true
	// - name: topic
	//   in: path
	//   description: name of the topic to add
	//   type: string
	//   required: true
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "422":
	//     "$ref": "#/responses/invalidTopicsError"
	//   "423":
	//     "$ref": "#/responses/repoArchivedError"
	span := utils.StartAPISpan(ctx, "api_repo_add_topic")
	defer span.End()

	topicName := strings.TrimSpace(strings.ToLower(ctx.PathParam("topic")))
	span.LogAPIAttrs(attribute.String("topic_name", topicName), attribute.Int("repo_access_mode", int(ctx.Repo.Permission.AccessMode)))
	if !logTopicListedBefore(ctx, span, topicName) {
		return
	}

	if !repo_model.ValidateTopic(topicName) {
		span.Outcome("refused_invalid_topic")
		ctx.JSON(http.StatusUnprocessableEntity, map[string]any{
			"invalidTopics": topicName,
			"message":       "Topic name is invalid",
		})
		return
	}

	// Prevent adding more topics than allowed to repo
	count, err := db.Count[repo_model.Topic](ctx, &repo_model.FindTopicOptions{
		RepoID: ctx.Repo.Repository.ID,
	})
	if err != nil {
		log.Error("CountTopics failed: %v", err)
		ctx.APIErrorInternal(err)
		return
	}
	span.LogAPIAttrs(attribute.Int64("repo_topic_rows_before", count))
	if count >= 25 {
		span.Outcome("refused_too_many_topics")
		ctx.JSON(http.StatusUnprocessableEntity, map[string]any{
			"message": "Exceeding maximum allowed topics per repo.",
		})
		return
	}

	_, err = repo_model.AddTopic(ctx, ctx.Repo.Repository.ID, topicName)
	if err != nil {
		log.Error("AddTopic failed: %v", err)
		ctx.APIErrorInternal(err)
		return
	}
	logTopicsAfter(ctx, span, topicName)

	ctx.Status(http.StatusNoContent)
}

// DeleteTopic removes topic name from repo
func DeleteTopic(ctx *context.APIContext) {
	// swagger:operation DELETE /repos/{owner}/{repo}/topics/{topic} repository repoDeleteTopic
	// ---
	// summary: Delete a topic from a repository
	// produces:
	//   - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repo
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repo
	//   type: string
	//   required: true
	// - name: topic
	//   in: path
	//   description: name of the topic to delete
	//   type: string
	//   required: true
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "422":
	//     "$ref": "#/responses/invalidTopicsError"
	//   "423":
	//     "$ref": "#/responses/repoArchivedError"
	span := utils.StartAPISpan(ctx, "api_repo_delete_topic")
	defer span.End()

	topicName := strings.TrimSpace(strings.ToLower(ctx.PathParam("topic")))
	span.LogAPIAttrs(attribute.String("topic_name", topicName), attribute.Int("repo_access_mode", int(ctx.Repo.Permission.AccessMode)))
	if !logTopicListedBefore(ctx, span, topicName) {
		return
	}
	rowsBefore, err := db.Count[repo_model.Topic](ctx, &repo_model.FindTopicOptions{RepoID: ctx.Repo.Repository.ID})
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	span.LogAPIAttrs(attribute.Int64("repo_topic_rows_before", rowsBefore))

	if !repo_model.ValidateTopic(topicName) {
		span.Outcome("refused_invalid_topic")
		ctx.JSON(http.StatusUnprocessableEntity, map[string]any{
			"invalidTopics": topicName,
			"message":       "Topic name is invalid",
		})
		return
	}

	topic, err := repo_model.DeleteTopic(ctx, ctx.Repo.Repository.ID, topicName)
	if err != nil {
		log.Error("DeleteTopic failed: %v", err)
		ctx.APIErrorInternal(err)
		return
	}

	logTopicsAfter(ctx, span, topicName)
	if topic == nil {
		span.Outcome("refused_topic_not_found")
		ctx.APIErrorNotFound()
		return
	}

	ctx.Status(http.StatusNoContent)
}

// TopicSearch search for creating topic
func TopicSearch(ctx *context.APIContext) {
	// swagger:operation GET /topics/search repository topicSearch
	// ---
	// summary: search topics via keyword
	// produces:
	//   - application/json
	// parameters:
	//   - name: q
	//     in: query
	//     description: keywords to search
	//     required: true
	//     type: string
	//   - name: page
	//     in: query
	//     description: page number of results to return (1-based)
	//     type: integer
	//   - name: limit
	//     in: query
	//     description: page size of results
	//     type: integer
	// responses:
	//   "200":
	//     "$ref": "#/responses/TopicListResponse"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_repo_topic_search")
	defer span.End()

	opts := &repo_model.FindTopicOptions{
		Keyword:     ctx.FormString("q"),
		ListOptions: utils.GetListOptions(ctx),
	}

	topics, total, err := db.FindAndCount[repo_model.Topic](ctx, opts)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	topicResponses := make([]*api.TopicResponse, len(topics))
	notMatching := 0
	for i, topic := range topics {
		topicResponses[i] = convert.ToTopicResponse(topic)
		if !strings.Contains(strings.ToLower(topic.Name), strings.ToLower(opts.Keyword)) {
			notMatching++
		}
	}
	span.LogAPIAttrs(attribute.Int("search_keyword_length", len(opts.Keyword)), attribute.Int("list_page", opts.Page),
		attribute.Int("list_page_size", opts.PageSize), attribute.Int("list_items_returned", len(topics)), attribute.Int64("list_total", total),
		attribute.Int("topics_not_matching_returned", notMatching))

	ctx.SetTotalCountHeader(total)
	ctx.JSON(http.StatusOK, api.TopicListResponse{
		Topics: topicResponses,
	})
}

// logTopicsAfter reads the topics back, from the link rows and from the repository's own list, which must agree.
// logTopicListedBefore reads the repo_topic rows, not the cached repository.topics column.
func logTopicListedBefore(ctx *context.APIContext, span *utils.APISpan, topicName string) bool {
	topic, err := repo_model.GetRepoTopicByName(ctx, ctx.Repo.Repository.ID, topicName)
	if err != nil {
		ctx.APIErrorInternal(err)
		return false
	}
	span.LogAPIAttrs(attribute.Bool("topic_listed_before", topic != nil))
	return true
}

func logTopicsAfter(ctx *context.APIContext, span *utils.APISpan, topicName ...string) {
	rows, err := db.Count[repo_model.Topic](ctx, &repo_model.FindTopicOptions{RepoID: ctx.Repo.Repository.ID})
	if err != nil {
		span.Fail(err)
		return
	}
	repo, err := repo_model.GetRepositoryByID(ctx, ctx.Repo.Repository.ID)
	if err != nil {
		span.Fail(err)
		return
	}
	span.LogAPIAttrs(attribute.Int64("repo_topic_rows_after", rows), attribute.Int("repo_topics_stored_after", len(repo.Topics)))
	for _, name := range topicName {
		span.LogAPIAttrs(attribute.Bool("topic_listed_after", slices.Contains(repo.Topics, name)))
	}
}
