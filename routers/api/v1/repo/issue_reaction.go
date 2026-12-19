// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"errors"
	"net/http"

	issues_model "gitea.dev/models/issues"
	"gitea.dev/models/perm"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/setting"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/util"
	"gitea.dev/modules/web"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/context"
	"gitea.dev/services/convert"
	issue_service "gitea.dev/services/issue"

	"go.opentelemetry.io/otel/attribute"
	"xorm.io/builder"
)

// GetIssueCommentReactions list reactions of a comment from an issue
func GetIssueCommentReactions(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/issues/comments/{id}/reactions issue issueGetCommentReactions
	// ---
	// summary: Get a list of reactions from a comment of an issue
	// consumes:
	// - application/json
	// produces:
	// - application/json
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
	// - name: id
	//   in: path
	//   description: id of the comment to edit
	//   type: integer
	//   format: int64
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/ReactionList"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_repo_list_comment_reactions")
	defer span.End()

	comment, err := issues_model.GetCommentByID(ctx, ctx.PathParamInt64("id"))
	if err != nil {
		ctx.APIErrorAuto(err)
		return
	}

	if err := comment.LoadIssue(ctx); err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	logCommentFound(ctx, comment)

	if comment.Issue.RepoID != ctx.Repo.Repository.ID {
		span.Outcome("refused_other_repo")
		ctx.APIErrorNotFound()
		return
	}

	if !ctx.Repo.Permission.CanReadIssuesOrPulls(comment.Issue.IsPull) {
		span.Outcome("refused_cannot_read")
		ctx.APIError(http.StatusForbidden, "no permission to get reactions")
		return
	}

	span.LogAPIAttrs(attribute.Int64("comment_id", comment.ID), attribute.Int64("issue_id", comment.IssueID))
	reactions, _, err := issues_model.FindCommentReactions(ctx, comment.IssueID, comment.ID)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	logListedReactions(ctx, reactions, comment.IssueID, comment.ID)
	_, err = reactions.LoadUsers(ctx, ctx.Repo.Repository)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	var result []api.Reaction
	for _, r := range reactions {
		result = append(result, api.Reaction{
			User:     convert.ToUser(ctx, r.User, ctx.Doer),
			Reaction: r.Type,
			Created:  r.CreatedUnix.AsTime(),
		})
	}

	ctx.JSON(http.StatusOK, result)
}

// PostIssueCommentReaction add a reaction to a comment of an issue
func PostIssueCommentReaction(ctx *context.APIContext) {
	// swagger:operation POST /repos/{owner}/{repo}/issues/comments/{id}/reactions issue issuePostCommentReaction
	// ---
	// summary: Add a reaction to a comment of an issue
	// consumes:
	// - application/json
	// produces:
	// - application/json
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
	// - name: id
	//   in: path
	//   description: id of the comment to edit
	//   type: integer
	//   format: int64
	//   required: true
	// - name: content
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/EditReactionOption"
	// responses:
	//   "200":
	//     "$ref": "#/responses/Reaction"
	//   "201":
	//     "$ref": "#/responses/Reaction"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_repo_post_issue_comment_reaction")
	defer span.End()

	form := web.GetForm[*api.EditReactionOption](ctx)

	changeIssueCommentReaction(ctx, *form, true)
}

// DeleteIssueCommentReaction remove a reaction from a comment of an issue
func DeleteIssueCommentReaction(ctx *context.APIContext) {
	// swagger:operation DELETE /repos/{owner}/{repo}/issues/comments/{id}/reactions issue issueDeleteCommentReaction
	// ---
	// summary: Remove a reaction from a comment of an issue
	// consumes:
	// - application/json
	// produces:
	// - application/json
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
	// - name: id
	//   in: path
	//   description: id of the comment to edit
	//   type: integer
	//   format: int64
	//   required: true
	// - name: content
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/EditReactionOption"
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_repo_delete_issue_comment_reaction")
	defer span.End()

	form := web.GetForm[*api.EditReactionOption](ctx)

	changeIssueCommentReaction(ctx, *form, false)
}

func changeIssueCommentReaction(ctx *context.APIContext, form api.EditReactionOption, isCreateType bool) {
	comment, err := issues_model.GetCommentWithRepoID(ctx, ctx.Repo.Repository.ID, ctx.PathParamInt64("id"))
	if err != nil {
		ctx.APIErrorAuto(err)
		return
	}
	logCommentFound(ctx, comment)
	logReactionRequest(ctx, form.Reaction)
	if !issue_service.CanSelfChangeOrAccessContent(ctx.Doer, ctx.Repo.Permission, comment.Issue, comment.PosterID, perm.AccessModeRead) {
		utils.CurrentAPISpan(ctx).Outcome("refused_cannot_react")
		ctx.APIError(http.StatusForbidden, "no permission to change reaction")
		return
	}
	reactionCond := builder.Eq{"issue_id": comment.IssueID, "comment_id": comment.ID, "user_id": ctx.Doer.ID, "type": form.Reaction, "original_author_id": 0}
	onIssueCond := builder.Eq{"issue_id": comment.IssueID, "comment_id": 0, "user_id": ctx.Doer.ID, "type": form.Reaction, "original_author_id": 0}
	logReactionsSame(ctx, reactionCond, false)
	utils.LogCurrentAPIAttrs(ctx, attribute.Int64("reactions_on_issue_before", countRows(ctx, new(issues_model.Reaction), onIssueCond)))
	defer func() {
		logReactionsSame(ctx, reactionCond, true)
		utils.LogCurrentAPIAttrs(ctx, attribute.Int64("reactions_on_issue_after", countRows(ctx, new(issues_model.Reaction), onIssueCond)))
	}()

	if isCreateType {
		// PostIssueCommentReaction part
		reaction, err := issue_service.CreateCommentReaction(ctx, ctx.Doer, comment, form.Reaction)
		if err != nil {
			if issues_model.IsErrForbiddenIssueReaction(err) || errors.Is(err, user_model.ErrBlockedUser) {
				utils.CurrentAPISpan(ctx).Outcome(util.Iif(issues_model.IsErrForbiddenIssueReaction(err), "refused_reaction_not_allowed", "refused_blocked"))
				ctx.APIError(http.StatusForbidden, err.Error())
			} else if issues_model.IsErrReactionAlreadyExist(err) {
				utils.CurrentAPISpan(ctx).Outcome("skipped_exists")
				ctx.JSON(http.StatusOK, api.Reaction{
					User:     convert.ToUser(ctx, ctx.Doer, ctx.Doer),
					Reaction: reaction.Type,
					Created:  reaction.CreatedUnix.AsTime(),
				})
			} else {
				ctx.APIErrorInternal(err)
			}
			return
		}

		ctx.JSON(http.StatusCreated, api.Reaction{
			User:     convert.ToUser(ctx, ctx.Doer, ctx.Doer),
			Reaction: reaction.Type,
			Created:  reaction.CreatedUnix.AsTime(),
		})
	} else {
		// DeleteIssueCommentReaction part
		err = issues_model.DeleteCommentReaction(ctx, ctx.Doer.ID, comment.Issue.ID, comment.ID, form.Reaction)
		if err != nil {
			ctx.APIErrorInternal(err)
			return
		}
		ctx.Status(http.StatusNoContent)
	}
}

// logListedReactions counts the listed reactions that belong to another issue or comment than the one asked for.
func logListedReactions(ctx *context.APIContext, reactions issues_model.ReactionList, issueID, commentID int64) {
	var other int64
	for _, r := range reactions {
		other += util.Iif[int64](r.IssueID != issueID || r.CommentID != commentID, 1, 0)
	}
	utils.LogCurrentAPIAttrs(ctx, attribute.Int64("listed_count", int64(len(reactions))), attribute.Int64("listed_other_target_count", other))
}

// logReactionRequest logs the reaction asked for beside the reactions the instance allows.
func logReactionRequest(ctx *context.APIContext, reaction string) {
	utils.LogCurrentAPIAttrs(ctx, attribute.String("reaction_type", reaction), attribute.StringSlice("reactions_allowed", setting.UI.Reactions))
}

// logReactionsSame counts the actor's own reactions of the asked type on the issue or comment, apart from the change.
func logReactionsSame(ctx *context.APIContext, cond builder.Cond, after bool) {
	n := countRows(ctx, new(issues_model.Reaction), cond)
	if after {
		utils.LogCurrentAPIAttrs(ctx, attribute.Int64("reactions_same_after", n))
	} else {
		utils.LogCurrentAPIAttrs(ctx, attribute.Int64("reactions_same_before", n))
	}
}

// GetIssueReactions list reactions of an issue
func GetIssueReactions(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/issues/{index}/reactions issue issueGetIssueReactions
	// ---
	// summary: Get a list reactions of an issue
	// consumes:
	// - application/json
	// produces:
	// - application/json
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
	// - name: index
	//   in: path
	//   description: index of the issue
	//   type: integer
	//   format: int64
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
	//     "$ref": "#/responses/ReactionList"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_repo_list_issue_reactions")
	defer span.End()

	issue, err := issues_model.GetIssueWithAttrsByIndex(ctx, ctx.Repo.Repository.ID, ctx.PathParamInt64("index"))
	if err != nil {
		if issues_model.IsErrIssueNotExist(err) {
			ctx.APIErrorNotFound()
		} else {
			ctx.APIErrorInternal(err)
		}
		return
	}

	logIssueFound(ctx, issue)
	if !ctx.Repo.Permission.CanReadIssuesOrPulls(issue.IsPull) {
		span.Outcome("refused_cannot_read")
		ctx.APIError(http.StatusForbidden, "no permission to get reactions")
		return
	}

	reactions, count, err := issues_model.FindIssueReactions(ctx, issue.ID, utils.GetListOptions(ctx))
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	logListedReactions(ctx, reactions, issue.ID, 0)
	span.LogAPIAttrs(attribute.Int64("listed_total", count), attribute.Int64("search_page_size", int64(utils.GetListOptions(ctx).PageSize)))
	_, err = reactions.LoadUsers(ctx, ctx.Repo.Repository)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	var result []api.Reaction
	for _, r := range reactions {
		result = append(result, api.Reaction{
			User:     convert.ToUser(ctx, r.User, ctx.Doer),
			Reaction: r.Type,
			Created:  r.CreatedUnix.AsTime(),
		})
	}

	ctx.SetTotalCountHeader(count)
	ctx.JSON(http.StatusOK, result)
}

// PostIssueReaction add a reaction to an issue
func PostIssueReaction(ctx *context.APIContext) {
	// swagger:operation POST /repos/{owner}/{repo}/issues/{index}/reactions issue issuePostIssueReaction
	// ---
	// summary: Add a reaction to an issue
	// consumes:
	// - application/json
	// produces:
	// - application/json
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
	// - name: index
	//   in: path
	//   description: index of the issue
	//   type: integer
	//   format: int64
	//   required: true
	// - name: content
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/EditReactionOption"
	// responses:
	//   "200":
	//     "$ref": "#/responses/Reaction"
	//   "201":
	//     "$ref": "#/responses/Reaction"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_repo_post_issue_reaction")
	defer span.End()

	form := web.GetForm[*api.EditReactionOption](ctx)
	changeIssueReaction(ctx, *form, true)
}

// DeleteIssueReaction remove a reaction from an issue
func DeleteIssueReaction(ctx *context.APIContext) {
	// swagger:operation DELETE /repos/{owner}/{repo}/issues/{index}/reactions issue issueDeleteIssueReaction
	// ---
	// summary: Remove a reaction from an issue
	// consumes:
	// - application/json
	// produces:
	// - application/json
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
	// - name: index
	//   in: path
	//   description: index of the issue
	//   type: integer
	//   format: int64
	//   required: true
	// - name: content
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/EditReactionOption"
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_repo_delete_issue_reaction")
	defer span.End()

	form := web.GetForm[*api.EditReactionOption](ctx)
	changeIssueReaction(ctx, *form, false)
}

func changeIssueReaction(ctx *context.APIContext, form api.EditReactionOption, isCreateType bool) {
	issue, err := issues_model.GetIssueWithAttrsByIndex(ctx, ctx.Repo.Repository.ID, ctx.PathParamInt64("index"))
	if err != nil {
		if issues_model.IsErrIssueNotExist(err) {
			ctx.APIErrorNotFound()
		} else {
			ctx.APIErrorInternal(err)
		}
		return
	}
	logIssueFound(ctx, issue)
	logReactionRequest(ctx, form.Reaction)

	if !issue_service.CanSelfChangeOrAccessContent(ctx.Doer, ctx.Repo.Permission, issue, issue.PosterID, perm.AccessModeRead) {
		utils.CurrentAPISpan(ctx).Outcome("refused_cannot_react")
		ctx.APIError(http.StatusForbidden, "no permission to change reaction")
		return
	}
	reactionCond := builder.Eq{"issue_id": issue.ID, "comment_id": 0, "user_id": ctx.Doer.ID, "type": form.Reaction, "original_author_id": 0}
	onCommentsCond := builder.Eq{"issue_id": issue.ID, "user_id": ctx.Doer.ID, "type": form.Reaction, "original_author_id": 0}.And(builder.Neq{"comment_id": 0})
	logReactionsSame(ctx, reactionCond, false)
	utils.LogCurrentAPIAttrs(ctx, attribute.Int64("reactions_on_comments_before", countRows(ctx, new(issues_model.Reaction), onCommentsCond)))
	defer func() {
		logReactionsSame(ctx, reactionCond, true)
		utils.LogCurrentAPIAttrs(ctx, attribute.Int64("reactions_on_comments_after", countRows(ctx, new(issues_model.Reaction), onCommentsCond)))
	}()

	if isCreateType {
		// PostIssueReaction part
		reaction, err := issue_service.CreateIssueReaction(ctx, ctx.Doer, issue, form.Reaction)
		if err != nil {
			if issues_model.IsErrForbiddenIssueReaction(err) || errors.Is(err, user_model.ErrBlockedUser) {
				utils.CurrentAPISpan(ctx).Outcome(util.Iif(issues_model.IsErrForbiddenIssueReaction(err), "refused_reaction_not_allowed", "refused_blocked"))
				ctx.APIError(http.StatusForbidden, err.Error())
			} else if issues_model.IsErrReactionAlreadyExist(err) {
				utils.CurrentAPISpan(ctx).Outcome("skipped_exists")
				ctx.JSON(http.StatusOK, api.Reaction{
					User:     convert.ToUser(ctx, ctx.Doer, ctx.Doer),
					Reaction: reaction.Type,
					Created:  reaction.CreatedUnix.AsTime(),
				})
			} else {
				ctx.APIErrorInternal(err)
			}
			return
		}

		ctx.JSON(http.StatusCreated, api.Reaction{
			User:     convert.ToUser(ctx, ctx.Doer, ctx.Doer),
			Reaction: reaction.Type,
			Created:  reaction.CreatedUnix.AsTime(),
		})
	} else {
		// DeleteIssueReaction part
		err = issues_model.DeleteIssueReaction(ctx, ctx.Doer.ID, issue.ID, form.Reaction)
		if err != nil {
			ctx.APIErrorInternal(err)
			return
		}
		ctx.Status(http.StatusNoContent)
	}
}
