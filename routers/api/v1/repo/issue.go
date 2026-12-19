// Copyright 2016 The Gogs Authors. All rights reserved.
// Copyright 2018 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"gitea.dev/models/db"
	issues_model "gitea.dev/models/issues"
	access_model "gitea.dev/models/perm/access"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unit"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/container"
	issue_indexer "gitea.dev/modules/indexer/issues"
	"gitea.dev/modules/optional"
	"gitea.dev/modules/setting"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"
	"gitea.dev/modules/web"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/routers/common"
	"gitea.dev/services/context"
	"gitea.dev/services/convert"
	issue_service "gitea.dev/services/issue"

	"go.opentelemetry.io/otel/attribute"
	"xorm.io/builder"
)

// SearchIssues searches for issues across the repositories that the user has access to
func SearchIssues(ctx *context.APIContext) {
	// swagger:operation GET /repos/issues/search issue issueSearchIssues
	// ---
	// summary: Search for issues across the repositories that the user has access to
	// produces:
	// - application/json
	// parameters:
	// - name: state
	//   in: query
	//   description: State of the issue
	//   type: string
	//   enum: [open, closed, all]
	//   default: open
	// - name: labels
	//   in: query
	//   description: Comma-separated list of label names. Fetch only issues that have any of these labels. Non existent labels are discarded.
	//   type: string
	// - name: milestones
	//   in: query
	//   description: Comma-separated list of milestone names. Fetch only issues that have any of these milestones. Non existent milestones are discarded.
	//   type: string
	// - name: q
	//   in: query
	//   description: Search string
	//   type: string
	// - name: type
	//   in: query
	//   description: Filter by issue type
	//   type: string
	//   enum: [issues, pulls]
	// - name: since
	//   in: query
	//   description: Only show issues updated after the given time (RFC 3339 format)
	//   type: string
	//   format: date-time
	// - name: before
	//   in: query
	//   description: Only show issues updated before the given time (RFC 3339 format)
	//   type: string
	//   format: date-time
	// - name: assigned
	//   in: query
	//   description: Filter issues or pulls assigned to the authenticated user
	//   type: boolean
	//   default: false
	// - name: created
	//   in: query
	//   description: Filter issues or pulls created by the authenticated user
	//   type: boolean
	//   default: false
	// - name: mentioned
	//   in: query
	//   description: Filter issues or pulls mentioning the authenticated user
	//   type: boolean
	//   default: false
	// - name: review_requested
	//   in: query
	//   description: Filter pull requests where the authenticated user's review was requested
	//   type: boolean
	//   default: false
	// - name: reviewed
	//   in: query
	//   description: Filter pull requests reviewed by the authenticated user
	//   type: boolean
	//   default: false
	// - name: owner
	//   in: query
	//   description: Filter by repository owner
	//   type: string
	// - name: created_by
	//   in: query
	//   description: Only show items which were created by the given user
	//   type: string
	// - name: team
	//   in: query
	//   description: Filter by team (requires organization owner parameter)
	//   type: string
	// - name: page
	//   in: query
	//   description: Page number of results to return (1-based)
	//   type: integer
	//   minimum: 1
	//   default: 1
	// - name: limit
	//   in: query
	//   description: Number of items per page
	//   type: integer
	//   minimum: 0
	// responses:
	//   "200":
	//     "$ref": "#/responses/IssueList"
	//   "400":
	//     "$ref": "#/responses/error"
	//   "422":
	//     "$ref": "#/responses/validationError"
	span := utils.StartAPISpan(ctx, "api_repo_search_issues")
	defer span.End()

	before, since, err := context.GetQueryBeforeSince(ctx.Base)
	if err != nil {
		ctx.APIError(http.StatusUnprocessableEntity, err.Error())
		return
	}

	isClosed := common.ParseIssueFilterStateIsClosed(ctx.FormString("state"))

	repoIDs, allPublic, err := common.SearchIssuesRepoIDs(ctx, common.SearchIssuesRepoIDsOptions{
		Doer:       ctx.Doer,
		PublicOnly: ctx.PublicOnly,
		OwnerName:  ctx.FormString("owner"),
		TeamName:   ctx.FormString("team"),
	})
	if err != nil {
		if errors.Is(err, util.ErrNotExist) || errors.Is(err, util.ErrInvalidArgument) {
			ctx.APIError(http.StatusBadRequest, err.Error())
		} else {
			ctx.APIErrorInternal(err)
		}
		return
	}

	keyword := ctx.FormTrim("q")
	isPull := common.ParseIssueFilterTypeIsPull(ctx.FormString("type"))

	var includedAnyLabels []int64
	{
		labels := ctx.FormTrim("labels")
		var includedLabelNames []string
		if len(labels) > 0 {
			includedLabelNames = strings.Split(labels, ",")
		}
		includedAnyLabels, err = issues_model.GetLabelIDsByNames(ctx, includedLabelNames)
		if err != nil {
			ctx.APIErrorInternal(err)
			return
		}
	}

	var includedMilestones []int64
	{
		milestones := ctx.FormTrim("milestones")
		var includedMilestoneNames []string
		if len(milestones) > 0 {
			includedMilestoneNames = strings.Split(milestones, ",")
		}
		includedMilestones, err = issues_model.GetMilestoneIDsByNames(ctx, includedMilestoneNames)
		if err != nil {
			ctx.APIErrorInternal(err)
			return
		}
	}

	limit := util.IfZero(ctx.FormInt("limit"), setting.API.DefaultPagingNum)

	searchOpt := &issue_indexer.SearchOptions{
		Paginator: &db.ListOptions{
			PageSize: limit,
			Page:     ctx.FormInt("page"),
		},
		Keyword:             keyword,
		RepoIDs:             repoIDs,
		AllPublic:           allPublic,
		IsPull:              isPull,
		IsClosed:            isClosed,
		IncludedAnyLabelIDs: includedAnyLabels,
		MilestoneIDs:        includedMilestones,
		SortBy:              issue_indexer.SortByCreatedDesc,
	}

	if since != 0 {
		searchOpt.UpdatedAfterUnix = optional.Some(since)
	}
	if before != 0 {
		searchOpt.UpdatedBeforeUnix = optional.Some(before)
	}

	createdByID := getUserIDForFilter(ctx, "created_by")
	if ctx.Written() {
		return
	}
	if createdByID > 0 {
		searchOpt.PosterID = strconv.FormatInt(createdByID, 10)
	}

	if ctx.IsSigned {
		ctxUserID := ctx.Doer.ID
		if ctx.FormBool("created") {
			searchOpt.PosterID = strconv.FormatInt(ctxUserID, 10)
		}
		if ctx.FormBool("assigned") {
			searchOpt.AssigneeID = strconv.FormatInt(ctxUserID, 10)
		}
		if ctx.FormBool("mentioned") {
			searchOpt.MentionID = optional.Some(ctxUserID)
		}
		if ctx.FormBool("review_requested") {
			searchOpt.ReviewRequestedID = optional.Some(ctxUserID)
		}
		if ctx.FormBool("reviewed") {
			searchOpt.ReviewedID = optional.Some(ctxUserID)
		}
	}

	span.LogAPIAttrs(issueFilterAttrs(ctx, searchOpt)...)
	span.LogAPIAttrs(attribute.Int64("search_repo_count", int64(len(repoIDs))), attribute.Bool("search_all_public", allPublic),
		attribute.Bool("token_public_only", ctx.PublicOnly))
	ids, total, err := issue_indexer.SearchIssues(ctx, searchOpt)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	issues, err := issues_model.GetIssuesByIDs(ctx, ids, true)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	logListedIssues(ctx, issues, total, limit, searchOpt, true)

	ctx.SetLinkHeader(total, limit)
	ctx.SetTotalCountHeader(total)
	ctx.JSON(http.StatusOK, convert.ToAPIIssueList(ctx, ctx.Doer, issues))
}

// ListIssues list the issues of a repository
func ListIssues(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/issues issue issueListIssues
	// ---
	// summary: List a repository's issues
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
	// - name: state
	//   in: query
	//   description: whether issue is open or closed
	//   type: string
	//   enum: [closed, open, all]
	// - name: labels
	//   in: query
	//   description: comma separated list of label names. Fetch only issues that have any of this label names. Non existent labels are discarded.
	//   type: string
	// - name: q
	//   in: query
	//   description: search string
	//   type: string
	// - name: type
	//   in: query
	//   description: filter by type (issues / pulls) if set
	//   type: string
	//   enum: [issues, pulls]
	// - name: milestones
	//   in: query
	//   description: comma separated list of milestone names or ids. It uses names and fall back to ids. Fetch only issues that have any of this milestones. Non existent milestones are discarded
	//   type: string
	// - name: since
	//   in: query
	//   description: Only show items updated after the given time. This is a timestamp in RFC 3339 format
	//   type: string
	//   format: date-time
	//   required: false
	// - name: before
	//   in: query
	//   description: Only show items updated before the given time. This is a timestamp in RFC 3339 format
	//   type: string
	//   format: date-time
	//   required: false
	// - name: created_by
	//   in: query
	//   description: Only show items which were created by the given user
	//   type: string
	// - name: assigned_by
	//   in: query
	//   description: Only show items for which the given user is assigned
	//   type: string
	// - name: mentioned_by
	//   in: query
	//   description: Only show items in which the given user was mentioned
	//   type: string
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
	//     "$ref": "#/responses/IssueList"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_repo_list_issues")
	defer span.End()

	before, since, err := context.GetQueryBeforeSince(ctx.Base)
	if err != nil {
		ctx.APIError(http.StatusUnprocessableEntity, err.Error())
		return
	}

	isClosed := common.ParseIssueFilterStateIsClosed(ctx.FormString("state"))
	keyword := ctx.FormTrim("q")

	var labelIDs []int64
	if labelsParam := ctx.FormTrim("labels"); labelsParam != "" {
		labelIDs, err = issues_model.GetLabelIDsInRepoByNames(ctx, ctx.Repo.Repository.ID, strings.Split(labelsParam, ","))
		if err != nil {
			ctx.APIErrorInternal(err)
			return
		}
	}

	var mileIDs []int64
	if part := strings.Split(ctx.FormString("milestones"), ","); len(part) > 0 {
		for i := range part {
			// uses names and fall back to ids
			// non existent milestones are discarded
			mile, err := issues_model.GetMilestoneByRepoIDANDName(ctx, ctx.Repo.Repository.ID, part[i])
			if err == nil {
				mileIDs = append(mileIDs, mile.ID)
				continue
			}
			if !issues_model.IsErrMilestoneNotExist(err) {
				ctx.APIErrorInternal(err)
				return
			}
			id, err := strconv.ParseInt(part[i], 10, 64)
			if err != nil {
				continue
			}
			mile, err = issues_model.GetMilestoneByRepoID(ctx, ctx.Repo.Repository.ID, id)
			if err == nil {
				mileIDs = append(mileIDs, mile.ID)
				continue
			}
			if issues_model.IsErrMilestoneNotExist(err) {
				continue
			}
			ctx.APIErrorInternal(err)
		}
	}

	listOptions := utils.GetListOptions(ctx)

	isPull, ok := common.ParseIssueFilterTypeIsPullWithPermission(ctx.Repo.Permission, ctx.FormString("type"))
	span.LogAPIAttrs(attribute.String("issue_type_filter", ctx.FormString("type")),
		attribute.Int64("issues_access_mode", int64(ctx.Repo.Permission.UnitAccessMode(unit.TypeIssues))),
		attribute.Int64("pulls_access_mode", int64(ctx.Repo.Permission.UnitAccessMode(unit.TypePullRequests))),
		attribute.String("issue_type_chosen", util.Iif(!ok, "", util.Iif(!isPull.Has(), "all", util.Iif(isPull.Value(), "pulls", "issues")))))
	if !ok {
		span.Outcome("refused_cannot_read")
		ctx.APIError(http.StatusForbidden, "no permission to read issues or pulls")
		return
	}

	// FIXME: we should be more efficient here
	createdByID := getUserIDForFilter(ctx, "created_by")
	if ctx.Written() {
		return
	}
	assignedByID := getUserIDForFilter(ctx, "assigned_by")
	if ctx.Written() {
		return
	}
	mentionedByID := getUserIDForFilter(ctx, "mentioned_by")
	if ctx.Written() {
		return
	}

	searchOpt := &issue_indexer.SearchOptions{
		Paginator: &listOptions,
		Keyword:   keyword,
		RepoIDs:   []int64{ctx.Repo.Repository.ID},
		IsPull:    isPull,
		IsClosed:  isClosed,
		SortBy:    issue_indexer.SortByCreatedDesc,
	}
	if since != 0 {
		searchOpt.UpdatedAfterUnix = optional.Some(since)
	}
	if before != 0 {
		searchOpt.UpdatedBeforeUnix = optional.Some(before)
	}
	if len(labelIDs) == 1 && labelIDs[0] == 0 {
		searchOpt.NoLabelOnly = true
	} else {
		for _, labelID := range labelIDs {
			if labelID > 0 {
				searchOpt.IncludedLabelIDs = append(searchOpt.IncludedLabelIDs, labelID)
			} else {
				searchOpt.ExcludedLabelIDs = append(searchOpt.ExcludedLabelIDs, -labelID)
			}
		}
	}

	if len(mileIDs) == 1 && mileIDs[0] == db.NoConditionID {
		searchOpt.MilestoneIDs = []int64{0}
	} else {
		searchOpt.MilestoneIDs = mileIDs
	}

	if createdByID > 0 {
		searchOpt.PosterID = strconv.FormatInt(createdByID, 10)
	}
	if assignedByID > 0 {
		searchOpt.AssigneeID = strconv.FormatInt(assignedByID, 10)
	}
	if mentionedByID > 0 {
		searchOpt.MentionID = optional.Some(mentionedByID)
	}

	span.LogAPIAttrs(issueFilterAttrs(ctx, searchOpt)...)
	ids, total, err := issue_indexer.SearchIssues(ctx, searchOpt)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	issues, err := issues_model.GetIssuesByIDs(ctx, ids, true)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	logListedIssues(ctx, issues, total, listOptions.PageSize, searchOpt, false)

	ctx.SetLinkHeader(total, listOptions.PageSize)
	ctx.SetTotalCountHeader(total)
	ctx.JSON(http.StatusOK, convert.ToAPIIssueList(ctx, ctx.Doer, issues))
}

func getUserIDForFilter(ctx *context.APIContext, queryName string) int64 {
	userName := ctx.FormString(queryName)
	if len(userName) == 0 {
		return 0
	}

	user, err := user_model.GetUserByName(ctx, userName)
	if err != nil {
		utils.CurrentAPISpan(ctx).Outcome("refused_unknown_filter_user")
		ctx.APIErrorAuto(err)
		return 0
	}
	return user.ID
}

// issueFilterAttrs are the filters an issue list asked for, raw beside what the search was given.
func issueFilterAttrs(ctx *context.APIContext, opt *issue_indexer.SearchOptions) []attribute.KeyValue {
	posterID, _ := strconv.ParseInt(opt.PosterID, 10, 64)
	assigneeID, _ := strconv.ParseInt(opt.AssigneeID, 10, 64)
	return []attribute.KeyValue{
		attribute.String("issue_state_filter", ctx.FormString("state")), attribute.String("issue_type_filter", ctx.FormString("type")),
		attribute.Int64("search_keyword_length", int64(len(opt.Keyword))), attribute.Int64("search_page_size", int64(opt.Paginator.PageSize)),
		attribute.Int64("poster_filter_id", posterID), attribute.Int64("assignee_filter_id", assigneeID),
		attribute.Int64("milestones_filter_requested", int64(len(opt.MilestoneIDs))),
		attribute.Int64("labels_filter_included", int64(len(opt.IncludedLabelIDs))), attribute.Int64("labels_filter_excluded", int64(len(opt.ExcludedLabelIDs))),
		attribute.Bool("labels_filter_none_only", opt.NoLabelOnly),
	}
}

// logListedIssues logs what an issue list answered, counted from the rows it returns rather than from the search's filter.
func logListedIssues(ctx *context.APIContext, issues issues_model.IssueList, total int64, pageSize int, opt *issue_indexer.SearchOptions, acrossRepos bool) {
	if err := issues.LoadLabels(ctx); err != nil {
		utils.CurrentAPISpan(ctx).Fail(err)
		return
	}
	if err := issues.LoadAssignees(ctx); err != nil {
		utils.CurrentAPISpan(ctx).Fail(err)
		return
	}
	if _, err := issues.LoadRepositories(ctx); acrossRepos && err != nil {
		utils.CurrentAPISpan(ctx).Fail(err)
		return
	}
	posterID, _ := strconv.ParseInt(opt.PosterID, 10, 64)
	assigneeID, _ := strconv.ParseInt(opt.AssigneeID, 10, 64)
	milestones := container.SetOf(opt.MilestoneIDs...)
	var pulls, closed, otherRepo, otherPoster, otherAssignee, otherMilestone, labelMismatch, unreadable, private int64
	perms := map[int64]access_model.Permission{}
	for _, issue := range issues {
		pulls += util.Iif[int64](issue.IsPull, 1, 0)
		closed += util.Iif[int64](issue.IsClosed, 1, 0)
		if !acrossRepos && issue.RepoID != ctx.Repo.Repository.ID {
			otherRepo++
		}
		if posterID > 0 && issue.PosterID != posterID {
			otherPoster++
		}
		if assigneeID > 0 && !slices.ContainsFunc(issue.Assignees, func(u *user_model.User) bool { return u.ID == assigneeID }) {
			otherAssignee++
		}
		if len(milestones) > 0 && !milestones.Contains(issue.MilestoneID) {
			otherMilestone++
		}
		labelIDs := container.SetOf[int64]()
		for _, l := range issue.Labels {
			labelIDs.Add(l.ID)
		}
		if (opt.NoLabelOnly && len(labelIDs) > 0) || !labelIDs.Contains(opt.IncludedLabelIDs...) || slices.ContainsFunc(opt.ExcludedLabelIDs, func(id int64) bool { return labelIDs.Contains(id) }) {
			labelMismatch++
		}
		if acrossRepos {
			perm, ok := perms[issue.RepoID]
			if !ok {
				var err error
				if perm, err = access_model.GetDoerRepoPermission(ctx, issue.Repo, ctx.Doer); err != nil {
					utils.CurrentAPISpan(ctx).Fail(err)
					return
				}
				perms[issue.RepoID] = perm
			}
			unreadable += util.Iif[int64](perm.CanReadIssuesOrPulls(issue.IsPull), 0, 1)
			private += util.Iif[int64](issue.Repo.IsPrivate, 1, 0)
		}
	}
	attrs := []attribute.KeyValue{
		attribute.Int64("listed_count", int64(len(issues))), attribute.Int64("listed_total", total), attribute.Int64("listed_pull_count", pulls),
		attribute.Int64("listed_closed_count", closed), attribute.Int64("listed_other_poster_count", otherPoster),
		attribute.Int64("listed_other_assignee_count", otherAssignee), attribute.Int64("listed_other_milestone_count", otherMilestone),
	}
	if acrossRepos {
		attrs = append(attrs, attribute.Int64("listed_unreadable_count", unreadable), attribute.Int64("listed_private_count", private))
	} else {
		attrs = append(attrs, attribute.Int64("listed_other_repo_count", otherRepo), attribute.Int64("listed_label_mismatch_count", labelMismatch))
	}
	utils.LogCurrentAPIAttrs(ctx, attrs...)
}

// GetIssue get an issue of a repository
func GetIssue(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/issues/{index} issue issueGetIssue
	// ---
	// summary: Get an issue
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
	//   description: index of the issue to get
	//   type: integer
	//   format: int64
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/Issue"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_read", attribute.String("api_operation", "repo.GetIssue"))
	defer span.End()

	issue := getRepoIssueByIndexForDoer(ctx, ctx.PathParamInt64("index"))
	if issue == nil {
		return
	}
	if err := issue.LoadAttributes(ctx); err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	ctx.JSON(http.StatusOK, convert.ToAPIIssue(ctx, ctx.Doer, issue))
}

// CreateIssue create an issue of a repository
func CreateIssue(ctx *context.APIContext) {
	// swagger:operation POST /repos/{owner}/{repo}/issues issue issueCreateIssue
	// ---
	// summary: Create an issue. If using deadline only the date will be taken into account, and time of day ignored.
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
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/CreateIssueOption"
	// responses:
	//   "201":
	//     "$ref": "#/responses/Issue"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "412":
	//     "$ref": "#/responses/error"
	//   "422":
	//     "$ref": "#/responses/validationError"
	//   "423":
	//     "$ref": "#/responses/repoArchivedError"
	span := utils.StartAPISpan(ctx, "api_repo_create_issue")
	defer span.End()

	form := web.GetForm[*api.CreateIssueOption](ctx)
	span.LogAPIAttrs(attribute.Int64("unit_access_mode", int64(ctx.Repo.Permission.UnitAccessMode(unit.TypeIssues))),
		attribute.Int64("milestone_id_requested", form.Milestone), attribute.Int64("labels_requested", int64(len(form.Labels))),
		attribute.Int64("assignees_requested", int64(len(form.Assignees)+util.Iif(form.Assignee != "", 1, 0))), attribute.Bool("issue_closed_requested", form.Closed))
	var deadlineUnix timeutil.TimeStamp
	if form.Deadline != nil && ctx.Repo.Permission.CanWrite(unit.TypeIssues) {
		deadlineUnix = timeutil.TimeStamp(form.Deadline.Unix())
	}

	issue := &issues_model.Issue{
		RepoID:       ctx.Repo.Repository.ID,
		Repo:         ctx.Repo.Repository,
		Title:        form.Title,
		PosterID:     ctx.Doer.ID,
		Poster:       ctx.Doer,
		Content:      form.Body,
		Ref:          form.Ref,
		DeadlineUnix: deadlineUnix,
	}

	assigneeIDs := make([]int64, 0)
	var err error
	if ctx.Repo.Permission.CanWrite(unit.TypeIssues) {
		issue.MilestoneID = form.Milestone
		assigneeIDs, err = issues_model.MakeIDsFromAPIAssigneesToAdd(ctx, form.Assignee, form.Assignees)
		if err != nil {
			if user_model.IsErrUserNotExist(err) {
				ctx.APIError(http.StatusUnprocessableEntity, fmt.Sprintf("Assignee does not exist: [name: %s]", err))
			} else {
				ctx.APIErrorInternal(err)
			}
			return
		}

		// Check if the passed assignees is assignable
		for _, aID := range assigneeIDs {
			assignee, err := user_model.GetUserByID(ctx, aID)
			if err != nil {
				ctx.APIErrorInternal(err)
				return
			}

			valid, err := access_model.CanBeAssigned(ctx, assignee, ctx.Repo.Repository)
			if err != nil {
				ctx.APIErrorInternal(err)
				return
			}
			if !valid {
				span.Outcome("refused_assignee_not_assignable")
				ctx.APIError(http.StatusUnprocessableEntity, repo_model.ErrUserDoesNotHaveAccessToRepo{UserID: aID, RepoName: ctx.Repo.Repository.Name}.Error())
				return
			}
		}
		span.LogAPIAttrs(attribute.Int64("assignee_ids_requested", int64(len(container.SetOf(assigneeIDs...)))), attribute.Int64("issue_deadline_requested", int64(deadlineUnix)))
	} else {
		// setting labels is not allowed if user is not a writer
		form.Labels = make([]int64, 0)
	}

	if err := issue_service.NewIssue(ctx, ctx.Repo.Repository, issue, form.Labels, nil, assigneeIDs, form.Projects); err != nil {
		if errors.Is(err, user_model.ErrBlockedUser) {
			ctx.APIError(http.StatusForbidden, err.Error())
		} else if errors.Is(err, util.ErrPermissionDenied) || errors.Is(err, util.ErrNotExist) {
			ctx.APIError(http.StatusBadRequest, err.Error())
		} else {
			ctx.APIErrorInternal(err)
		}
		return
	}

	if form.Closed {
		if err := issue_service.CloseIssue(ctx, issue, ctx.Doer, ""); err != nil {
			if issues_model.IsErrDependenciesLeft(err) {
				span.Outcome("refused_open_dependencies")
				ctx.APIError(http.StatusPreconditionFailed, "cannot close this issue because it still has open dependencies")
				return
			}
			ctx.APIErrorInternal(err)
			return
		}
	}

	// Refetch from database to assign some automatic values
	issue, err = issues_model.GetIssueByID(ctx, issue.ID)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	logIssueAfter(ctx, span, issue)
	ctx.JSON(http.StatusCreated, convert.ToAPIIssue(ctx, ctx.Doer, issue))
}

// EditIssue modify an issue of a repository
func EditIssue(ctx *context.APIContext) {
	// swagger:operation PATCH /repos/{owner}/{repo}/issues/{index} issue issueEditIssue
	// ---
	// summary: Edit an issue. If using deadline only the date will be taken into account, and time of day ignored.
	// description: |
	//   Pass `content_version` to enable optimistic locking on body edits.
	//   If the version doesn't match the current value, the request fails with 409 Conflict.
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
	//   description: index of the issue to edit
	//   type: integer
	//   format: int64
	//   required: true
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/EditIssueOption"
	// responses:
	//   "201":
	//     "$ref": "#/responses/Issue"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "412":
	//     "$ref": "#/responses/error"
	//   "423":
	//     "$ref": "#/responses/repoArchivedError"
	span := utils.StartAPISpan(ctx, "api_repo_edit_issue")
	defer span.End()

	form := web.GetForm[*api.EditIssueOption](ctx)
	issue := getRepoIssueByIndexForDoer(ctx, ctx.PathParamInt64("index"))
	if issue == nil {
		return
	}
	canWrite := ctx.Repo.Permission.CanWriteIssuesOrPulls(issue.IsPull)
	writerFields := 0
	for _, given := range []bool{form.Deadline != nil || form.RemoveDeadline != nil, form.Assignees != nil || form.Assignee != nil, form.Milestone != nil, form.Projects != nil} {
		writerFields += util.Iif(given, 1, 0)
	}
	span.LogAPIAttrs(attribute.Int64("milestone_id_before", issue.MilestoneID), attribute.Int64("issue_deadline_before", int64(issue.DeadlineUnix)),
		attribute.Int64("issue_writer_fields_requested", int64(writerFields)))
	if form.State != nil {
		span.LogAPIAttrs(attribute.String("issue_state_requested", *form.State))
	}
	if form.Milestone != nil {
		span.LogAPIAttrs(attribute.Int64("milestone_id_requested", *form.Milestone))
	}

	err := issue.LoadAttributes(ctx)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}

	if !issue.IsPoster(ctx.Doer.ID) && !canWrite {
		span.Outcome("refused_not_poster_or_writer")
		ctx.Status(http.StatusForbidden)
		return
	}

	// Fail fast: if content_version is provided and already stale, reject
	// before any mutations. The DB-level check in ChangeContent still
	// handles concurrent requests.
	// TODO: wrap all mutations in a transaction to fully prevent partial writes.
	if form.ContentVersion != nil && *form.ContentVersion != issue.ContentVersion {
		ctx.APIError(http.StatusConflict, issues_model.ErrIssueAlreadyChanged.Error())
		return
	}

	if len(form.Title) > 0 {
		err = issue_service.ChangeTitle(ctx, issue, ctx.Doer, form.Title)
		if err != nil {
			ctx.APIErrorInternal(err)
			return
		}
	}
	if form.Body != nil {
		contentVersion := issue.ContentVersion
		if form.ContentVersion != nil {
			contentVersion = *form.ContentVersion
		}
		err = issue_service.ChangeContent(ctx, issue, ctx.Doer, *form.Body, contentVersion)
		if err != nil {
			if errors.Is(err, issues_model.ErrIssueAlreadyChanged) {
				ctx.APIError(http.StatusConflict, err.Error())
				return
			}

			ctx.APIErrorInternal(err)
			return
		}
	}
	if form.Ref != nil {
		err = issue_service.ChangeIssueRef(ctx, issue, ctx.Doer, *form.Ref)
		if err != nil {
			ctx.APIErrorInternal(err)
			return
		}
	}

	// Update or remove the deadline, only if set and allowed
	if (form.Deadline != nil || form.RemoveDeadline != nil) && canWrite {
		var deadlineUnix timeutil.TimeStamp

		if form.RemoveDeadline == nil || !*form.RemoveDeadline {
			if form.Deadline == nil {
				ctx.APIError(http.StatusBadRequest, "The due_date cannot be empty")
				return
			}
			if !form.Deadline.IsZero() {
				deadline := time.Date(form.Deadline.Year(), form.Deadline.Month(), form.Deadline.Day(),
					23, 59, 59, 0, form.Deadline.Location())
				deadlineUnix = timeutil.TimeStamp(deadline.Unix())
			}
		}

		span.LogAPIAttrs(attribute.Int64("issue_deadline_requested", int64(deadlineUnix)))
		if err := issues_model.UpdateIssueDeadline(ctx, issue, deadlineUnix, ctx.Doer); err != nil {
			ctx.APIErrorInternal(err)
			return
		}
		issue.DeadlineUnix = deadlineUnix
	}

	// Add/delete assignees

	// Deleting is done the GitHub way (quote from their api documentation):
	// https://developer.github.com/v3/issues/#edit-an-issue
	// "assignees" (array): Logins for Users to assign to this issue.
	// Pass one or more user logins to replace the set of assignees on this Issue.
	// Send an empty array ([]) to clear all assignees from the Issue.

	if canWrite && (form.Assignees != nil || form.Assignee != nil) {
		oneAssignee := ""
		if form.Assignee != nil {
			oneAssignee = *form.Assignee
		}

		err = issue_service.UpdateAssignees(ctx, issue, oneAssignee, form.Assignees, ctx.Doer)
		if err != nil {
			if errors.Is(err, user_model.ErrBlockedUser) {
				ctx.APIError(http.StatusForbidden, err.Error())
			} else {
				ctx.APIErrorInternal(err)
			}
			return
		}
	}

	if canWrite && form.Milestone != nil &&
		issue.MilestoneID != *form.Milestone {
		oldMilestoneID := issue.MilestoneID
		issue.MilestoneID = *form.Milestone
		if issue.MilestoneID > 0 {
			issue.Milestone, err = issues_model.GetMilestoneByRepoID(ctx, ctx.Repo.Repository.ID, *form.Milestone)
			if err != nil {
				ctx.APIErrorInternal(err)
				return
			}
		} else {
			issue.Milestone = nil
		}
		if err = issue_service.ChangeMilestoneAssign(ctx, issue, ctx.Doer, oldMilestoneID); err != nil {
			ctx.APIErrorInternal(err)
			return
		}
	}
	if form.State != nil {
		if issue.IsPull {
			if err := issue.LoadPullRequest(ctx); err != nil {
				ctx.APIErrorInternal(err)
				return
			}
			if issue.PullRequest.HasMerged {
				span.Outcome("refused_already_merged")
				ctx.APIError(http.StatusPreconditionFailed, "cannot change state of this pull request, it was already merged")
				return
			}
		}

		state := api.StateType(*form.State)
		closeOrReopenIssue(ctx, issue, state)
		if ctx.Written() {
			return
		}
	}

	// Update projects if provided
	if canWrite && form.Projects != nil {
		if err := issues_model.IssueAssignOrRemoveProject(ctx, issue, ctx.Doer, *form.Projects); err != nil {
			if errors.Is(err, util.ErrPermissionDenied) || errors.Is(err, util.ErrNotExist) {
				ctx.APIError(http.StatusBadRequest, err.Error())
			} else {
				ctx.APIErrorInternal(err)
			}
			return
		}
	}

	// Refetch from database to assign some automatic values
	issue, err = issues_model.GetIssueByID(ctx, issue.ID)
	if err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	logIssueAfter(ctx, span, issue)
	if err = issue.LoadMilestone(ctx); err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	ctx.JSON(http.StatusCreated, convert.ToAPIIssue(ctx, ctx.Doer, issue))
}

func DeleteIssue(ctx *context.APIContext) {
	// swagger:operation DELETE /repos/{owner}/{repo}/issues/{index} issue issueDelete
	// ---
	// summary: Delete an issue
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
	//   description: index of issue to delete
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
	//   "423":
	//     "$ref": "#/responses/repoArchivedError"
	span := utils.StartAPISpan(ctx, "api_repo_delete_issue")
	defer span.End()

	issue := getRepoIssueByIndexForDoer(ctx, ctx.PathParamInt64("index"))
	if issue == nil {
		return
	}
	logActorRepoAccess(ctx)

	if err := issue_service.DeleteIssue(ctx, ctx.Doer, issue); err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	_, err := issues_model.GetIssueByID(ctx, issue.ID)
	if err != nil && !issues_model.IsErrIssueNotExist(err) {
		span.Fail(err)
	}
	span.LogAPIAttrs(attribute.Bool("issue_exists_after", err == nil))

	ctx.Status(http.StatusNoContent)
}

// UpdateIssueDeadline updates an issue deadline
func UpdateIssueDeadline(ctx *context.APIContext) {
	// swagger:operation POST /repos/{owner}/{repo}/issues/{index}/deadline issue issueEditIssueDeadline
	// ---
	// summary: Set an issue deadline. If set to null, the deadline is deleted. If using deadline only the date will be taken into account, and time of day ignored.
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
	//   description: index of the issue to create or update a deadline on
	//   type: integer
	//   format: int64
	//   required: true
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/EditDeadlineOption"
	// responses:
	//   "201":
	//     "$ref": "#/responses/IssueDeadline"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	span := utils.StartAPISpan(ctx, "api_repo_update_issue_deadline")
	defer span.End()

	form := web.GetForm[*api.EditDeadlineOption](ctx)
	issue := getRepoIssueByIndexForDoer(ctx, ctx.PathParamInt64("index"))
	if issue == nil {
		return
	}

	if !ctx.Repo.Permission.CanWriteIssuesOrPulls(issue.IsPull) {
		span.Outcome("refused_not_writer")
		ctx.APIError(http.StatusForbidden, "Not repo writer")
		return
	}

	deadlineUnix, _ := common.ParseAPIDeadlineToEndOfDay(form.Deadline)
	span.LogAPIAttrs(attribute.Int64("issue_deadline_before", int64(issue.DeadlineUnix)), attribute.Int64("issue_deadline_requested", int64(deadlineUnix)),
		attribute.Bool("issue_deadline_given", form.Deadline != nil && !form.Deadline.IsZero()))
	if err := issues_model.UpdateIssueDeadline(ctx, issue, deadlineUnix, ctx.Doer); err != nil {
		ctx.APIErrorInternal(err)
		return
	}
	if stored, err := issues_model.GetIssueByID(ctx, issue.ID); err != nil {
		span.Fail(err)
	} else {
		span.LogAPIAttrs(attribute.Int64("issue_deadline_after", int64(stored.DeadlineUnix)))
	}

	ctx.JSON(http.StatusCreated, api.IssueDeadline{Deadline: deadlineUnix.AsTimePtr()})
}

func closeOrReopenIssue(ctx *context.APIContext, issue *issues_model.Issue, state api.StateType) {
	utils.LogCurrentAPIAttrs(ctx, attribute.String("issue_state_requested", string(state)), attribute.Bool("issue_closed_before", issue.IsClosed))
	if state != api.StateOpen && state != api.StateClosed {
		utils.CurrentAPISpan(ctx).Outcome("refused_unknown_state")
		ctx.APIError(http.StatusPreconditionFailed, fmt.Sprintf("unknown state: %s", state))
		return
	}

	if state == api.StateClosed && !issue.IsClosed {
		if err := issue_service.CloseIssue(ctx, issue, ctx.Doer, ""); err != nil {
			if issues_model.IsErrDependenciesLeft(err) {
				utils.CurrentAPISpan(ctx).Outcome("refused_open_dependencies")
				ctx.APIError(http.StatusPreconditionFailed, "cannot close this issue or pull request because it still has open dependencies")
				return
			}
			ctx.APIErrorInternal(err)
			return
		}
	} else if state == api.StateOpen && issue.IsClosed {
		if err := issue_service.ReopenIssue(ctx, issue, ctx.Doer, ""); err != nil {
			ctx.APIErrorInternal(err)
			return
		}
	}
}

func getRepoIssueByIndexForDoer(ctx *context.APIContext, index int64) *issues_model.Issue {
	issue, err := issues_model.GetIssueByIndex(ctx, ctx.Repo.Repository.ID, index)
	if err != nil {
		ctx.APIErrorAuto(err)
		return nil
	}
	logIssueFound(ctx, issue)
	if !ctx.Repo.Permission.CanReadIssuesOrPulls(issue.IsPull) {
		utils.CurrentAPISpan(ctx).Outcome("refused_cannot_read")
		ctx.APIErrorNotFound()
		return nil
	}
	issue.Repo = ctx.Repo.Repository
	return issue
}

// logIssueFound logs the issue as found, beside the actor's access to its unit.
func logIssueFound(ctx *context.APIContext, issue *issues_model.Issue) {
	unitType := util.Iif(issue.IsPull, unit.TypePullRequests, unit.TypeIssues)
	utils.LogCurrentAPIAttrs(ctx,
		attribute.Int64("issue_id", issue.ID), attribute.Int64("issue_repo_id", issue.RepoID), attribute.Bool("issue_is_pull", issue.IsPull),
		attribute.Int64("issue_poster_id", issue.PosterID), attribute.Bool("issue_closed_before", issue.IsClosed), attribute.Bool("issue_locked", issue.IsLocked),
		attribute.Int64("unit_access_mode", int64(ctx.Repo.Permission.UnitAccessMode(unitType))),
	)
}

// logActorRepoAccess logs the actor's site and repository admin rights a handler compares beside the unit access.
func logActorRepoAccess(ctx *context.APIContext) {
	utils.LogCurrentAPIAttrs(ctx, attribute.Bool("actor_is_admin", ctx.Doer != nil && ctx.Doer.IsAdmin),
		attribute.Int64("repo_access_mode", int64(ctx.Repo.Permission.AccessMode)))
}

// countRows counts stored rows apart from the code under judgement.
func countRows(ctx *context.APIContext, bean any, cond builder.Cond) int64 {
	n, err := db.GetEngine(ctx).Where(cond).Count(bean)
	if err != nil {
		utils.CurrentAPISpan(ctx).Fail(err)
	}
	return n
}

// logIssueAfter logs the issue as stored after the write.
func logIssueAfter(ctx *context.APIContext, span *utils.APISpan, issue *issues_model.Issue) {
	if err := issue.LoadAssignees(ctx); err != nil {
		span.Fail(err)
		return
	}
	if err := issue.LoadLabels(ctx); err != nil {
		span.Fail(err)
		return
	}
	span.LogAPIAttrs(attribute.Int64("issue_id", issue.ID), attribute.Int64("issue_repo_id_after", issue.RepoID), attribute.Int64("issue_poster_id_after", issue.PosterID),
		attribute.Bool("issue_closed_after", issue.IsClosed), attribute.Int64("milestone_id_after", issue.MilestoneID), attribute.Int64("issue_deadline_after", int64(issue.DeadlineUnix)),
		attribute.Int64("assignees_after", int64(len(issue.Assignees))), attribute.Int64("issue_labels_after", int64(len(issue.Labels))))
}
