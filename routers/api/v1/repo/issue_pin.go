// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"net/http"

	issues_model "gitea.dev/models/issues"
	"gitea.dev/modules/setting"
	api "gitea.dev/modules/structs"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/context"
	"gitea.dev/services/convert"

	"go.opentelemetry.io/otel/attribute"
)

// PinIssue pins a issue
func PinIssue(ctx *context.APIContext) {
	span := utils.StartAction(ctx, "api_issue_pin_change", issueBase(ctx, attribute.String("api_pin_action", "pin"),
		attribute.Bool("doer_is_repo_admin", ctx.IsUserRepoAdmin()))...)
	defer utils.EndAction(ctx, span)
	// swagger:operation POST /repos/{owner}/{repo}/issues/{index}/pin issue pinIssue
	// ---
	// summary: Pin an Issue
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
	//   description: index of issue to pin
	//   type: integer
	//   format: int64
	//   required: true
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	issue := getRepoIssueByIndexForDoer(ctx, ctx.PathParamInt64("index"))
	if issue == nil {
		return
	}
	span.SetAttributes(issueFacts(ctx, issue)...)
	span.SetAttributes(pinFacts(ctx, issue)...)

	// If we don't do this, it will crash when trying to add the pin event to the comment history
	err := issue.LoadRepo(ctx)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	err = issues_model.PinIssue(ctx, issue, ctx.Doer)
	if err != nil {
		span.SetAttributes(attribute.Bool("api_pin_error_is_limit", issues_model.IsErrIssueMaxPinReached(err)))
		ctx.APIErrorInternal(err)
		return
	}
	span.SetAttributes(pinAfter(ctx, issue)...)

	ctx.Status(http.StatusNoContent)
}

// UnpinIssue unpins a Issue
func UnpinIssue(ctx *context.APIContext) {
	span := utils.StartAction(ctx, "api_issue_pin_change", issueBase(ctx, attribute.String("api_pin_action", "unpin"),
		attribute.Bool("doer_is_repo_admin", ctx.IsUserRepoAdmin()))...)
	defer utils.EndAction(ctx, span)
	// swagger:operation DELETE /repos/{owner}/{repo}/issues/{index}/pin issue unpinIssue
	// ---
	// summary: Unpin an Issue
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
	//   description: index of issue to unpin
	//   type: integer
	//   format: int64
	//   required: true
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	issue := getRepoIssueByIndexForDoer(ctx, ctx.PathParamInt64("index"))
	if issue == nil {
		return
	}
	span.SetAttributes(issueFacts(ctx, issue)...)
	span.SetAttributes(pinFacts(ctx, issue)...)

	// If we don't do this, it will crash when trying to add the unpin event to the comment history
	err := issue.LoadRepo(ctx)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	err = issues_model.UnpinIssue(ctx, issue, ctx.Doer)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	span.SetAttributes(pinAfter(ctx, issue)...)

	ctx.Status(http.StatusNoContent)
}

// MoveIssuePin moves a pinned Issue to a new Position
func MoveIssuePin(ctx *context.APIContext) {
	span := utils.StartAction(ctx, "api_issue_pin_change", issueBase(ctx, attribute.String("api_pin_action", "move"),
		attribute.Bool("doer_is_repo_admin", ctx.IsUserRepoAdmin()),
		attribute.Int("api_pin_position_requested", ctx.PathParamInt("position")))...)
	defer utils.EndAction(ctx, span)
	// swagger:operation PATCH /repos/{owner}/{repo}/issues/{index}/pin/{position} issue moveIssuePin
	// ---
	// summary: Moves the Pin to the given Position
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
	//   description: index of issue
	//   type: integer
	//   format: int64
	//   required: true
	// - name: position
	//   in: path
	//   description: the new position
	//   type: integer
	//   format: int64
	//   required: true
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	issue := getRepoIssueByIndexForDoer(ctx, ctx.PathParamInt64("index"))
	if issue == nil {
		return
	}
	span.SetAttributes(issueFacts(ctx, issue)...)
	span.SetAttributes(pinFacts(ctx, issue)...)

	err := issues_model.MovePin(ctx, issue, ctx.PathParamInt("position"))
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	span.SetAttributes(pinAfter(ctx, issue)...)

	ctx.Status(http.StatusNoContent)
}

// ListPinnedIssues returns a list of all pinned Issues
func ListPinnedIssues(ctx *context.APIContext) {
	span := utils.StartAction(ctx, "api_list", issueBase(ctx, attribute.String("api_list_name", "pinned_issues"))...)
	defer utils.EndAction(ctx, span)
	// swagger:operation GET /repos/{owner}/{repo}/issues/pinned repository repoListPinnedIssues
	// ---
	// summary: List a repo's pinned issues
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
	// responses:
	//   "200":
	//     "$ref": "#/responses/IssueList"
	//   "404":
	//     "$ref": "#/responses/notFound"
	issues, err := issues_model.GetPinnedIssues(ctx, ctx.Repo.Repository.ID, false)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	span.SetAttributes(listFacts(len(issues), -1, 0, 0)...)
	if pins, err := issues_model.GetIssuePinsByRepoID(ctx, ctx.Repo.Repository.ID, false); err == nil {
		span.SetAttributes(attribute.Int64("api_list_counter_total", int64(len(pins))))
	}

	ctx.JSON(http.StatusOK, convert.ToAPIIssueList(ctx, ctx.Doer, issues))
}

// ListPinnedPullRequests returns a list of all pinned PRs
func ListPinnedPullRequests(ctx *context.APIContext) {
	span := utils.StartAction(ctx, "api_list", issueBase(ctx, attribute.String("api_list_name", "pinned_pulls"))...)
	defer utils.EndAction(ctx, span)
	// swagger:operation GET /repos/{owner}/{repo}/pulls/pinned repository repoListPinnedPullRequests
	// ---
	// summary: List a repo's pinned pull requests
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
	// responses:
	//   "200":
	//     "$ref": "#/responses/PullRequestList"
	//   "404":
	//     "$ref": "#/responses/notFound"
	issues, err := issues_model.GetPinnedIssues(ctx, ctx.Repo.Repository.ID, true)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	span.SetAttributes(listFacts(len(issues), -1, 0, 0)...)
	if pins, err := issues_model.GetIssuePinsByRepoID(ctx, ctx.Repo.Repository.ID, true); err == nil {
		span.SetAttributes(attribute.Int64("api_list_counter_total", int64(len(pins))))
	}

	apiPrs := make([]*api.PullRequest, len(issues))
	if err := issues.LoadPullRequests(ctx); err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	for i, currentIssue := range issues {
		pr := currentIssue.PullRequest
		if err = pr.LoadAttributes(ctx); err != nil {
			ctx.APIErrorInternal(err)
			return
		}

		if err = pr.LoadBaseRepo(ctx); err != nil {
			ctx.APIErrorInternal(err)
			return
		}

		if err = pr.LoadHeadRepo(ctx); err != nil {
			ctx.APIErrorInternal(err)
			return
		}

		apiPrs[i] = convert.ToAPIPullRequest(ctx, pr, ctx.Doer)
	}

	ctx.JSON(http.StatusOK, &apiPrs)
}

// AreNewIssuePinsAllowed returns if new issues pins are allowed
func AreNewIssuePinsAllowed(ctx *context.APIContext) {
	span := utils.StartAction(ctx, "api_issue_pin_allowance", issueBase(ctx, attribute.Int("issue_pins_max", setting.Repository.Issue.MaxPinned))...)
	defer utils.EndAction(ctx, span)
	// swagger:operation GET /repos/{owner}/{repo}/new_pin_allowed repository repoNewPinAllowed
	// ---
	// summary: Returns if new Issue Pins are allowed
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
	// responses:
	//   "200":
	//     "$ref": "#/responses/RepoNewIssuePinsAllowed"
	//   "404":
	//     "$ref": "#/responses/notFound"
	pinsAllowed := api.NewIssuePinsAllowed{}
	var err error

	pinsAllowed.Issues, err = issues_model.IsNewPinAllowed(ctx, ctx.Repo.Repository.ID, false)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	pinsAllowed.PullRequests, err = issues_model.IsNewPinAllowed(ctx, ctx.Repo.Repository.ID, true)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	issuePins, _ := issues_model.GetIssuePinsByRepoID(ctx, ctx.Repo.Repository.ID, false)
	pullPins, _ := issues_model.GetIssuePinsByRepoID(ctx, ctx.Repo.Repository.ID, true)
	span.SetAttributes(
		attribute.Int("api_pin_issue_count", len(issuePins)),
		attribute.Int("api_pin_pull_count", len(pullPins)),
		attribute.Bool("api_pin_allowed_issues", pinsAllowed.Issues),
		attribute.Bool("api_pin_allowed_pulls", pinsAllowed.PullRequests))
	ctx.JSON(http.StatusOK, pinsAllowed)
}

// pinFacts is what the repository holds pinned, and whether this issue is among it, before a pin change.
func pinFacts(ctx *context.APIContext, issue *issues_model.Issue) []attribute.KeyValue {
	out := []attribute.KeyValue{attribute.Int("issue_pins_max", setting.Repository.Issue.MaxPinned)}
	if pins, err := issues_model.GetIssuePinsByRepoID(ctx, issue.RepoID, issue.IsPull); err == nil {
		out = append(out, attribute.Int("issue_pins_before", len(pins)))
	}
	_, err := issues_model.GetIssuePin(ctx, issue)
	return append(out, attribute.Bool("api_pin_issue_is_pinned", err == nil))
}

// pinAfter is the pins the repository holds after a pin change, and where this issue sits among them (0 when not pinned).
func pinAfter(ctx *context.APIContext, issue *issues_model.Issue) []attribute.KeyValue {
	var out []attribute.KeyValue
	if pins, err := issues_model.GetIssuePinsByRepoID(ctx, issue.RepoID, issue.IsPull); err == nil {
		out = append(out, attribute.Int("issue_pins_after", len(pins)))
	}
	order := 0
	if pin, err := issues_model.GetIssuePin(ctx, issue); err == nil {
		order = pin.PinOrder
	}
	return append(out, attribute.Int("api_pin_position_after", order))
}
