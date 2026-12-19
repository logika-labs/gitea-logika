// Copyright 2024 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package project

import (
	"context"
	"errors"
	"slices"
	"strings"

	"gitea.dev/models/db"
	issues_model "gitea.dev/models/issues"
	access_model "gitea.dev/models/perm/access"
	project_model "gitea.dev/models/project"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/optional"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"xorm.io/builder"
)

// startColumnAssign opens a project_issue_column_assign span with the issue's placement before the change
func startColumnAssign(ctx context.Context, action string, doer *user_model.User, issue *issues_model.Issue, column *project_model.Column) (context.Context, trace.Span) {
	return tracer.Start(ctx, "project_issue_column_assign", trace.WithAttributes(
		attribute.String("issue_column_action", action),
		attribute.Int64("issue_id", issue.ID),
		attribute.Int64("project_id", column.ProjectID),
		attribute.Int64("column_id", column.ID),
		attribute.Bool("column_is_default", column.Default),
		attribute.Int64("actor_id", doer.ID),
		attribute.Int64("issue_column_placed_before", issueColumnInProject(ctx, issue.ID, column.ProjectID)),
		attribute.Int64("issue_projects_before", countRows(ctx, "project_issue", "issue_id = ?", issue.ID)),
	))
}

func endColumnAssign(ctx context.Context, span trace.Span, issue *issues_model.Issue, column *project_model.Column, err error) {
	outcome := "done"
	switch {
	case err == nil:
	case errors.Is(err, ErrIssueNotInProject):
		outcome = "refused_not_in_project"
	case errors.Is(err, util.ErrNotExist):
		outcome = "refused_not_in_column"
	default:
		outcome = "failed"
		failSpan(span, err)
	}
	span.SetAttributes(
		attribute.String("outcome", outcome),
		attribute.Int64("issue_column_placed_after", issueColumnInProject(ctx, issue.ID, column.ProjectID)),
		attribute.Int64("issue_projects_after", countRows(ctx, "project_issue", "issue_id = ?", issue.ID)),
	)
	span.End()
}

// ErrIssueNotInProject unwraps as ErrUnprocessableContent, not ErrNotExist: ctx.ServerError
// diverts ErrNotExist to a 404, which would hide this from the web caller's logs.
var ErrIssueNotInProject = util.ErrorWrap(util.ErrUnprocessableContent, "all issues have to be added to a project first")

// AddIssueToColumn assigns the issue to the column's project if needed, then places it in
// the column. One transaction, so a failure cannot strand it in the default column.
func AddIssueToColumn(ctx context.Context, doer *user_model.User, issue *issues_model.Issue, column *project_model.Column) (err error) {
	ctx, span := startColumnAssign(ctx, "add", doer, issue, column)
	defer func() { endColumnAssign(ctx, span, issue, column, err) }()
	return db.WithTx(ctx, func(ctx context.Context) error {
		projectIDs, err := issue.ProjectIDs(ctx)
		if err != nil {
			return err
		}
		if !slices.Contains(projectIDs, column.ProjectID) {
			// lands in the default column, the move below puts it in the requested one
			if err := issues_model.IssueAssignOrRemoveProject(ctx, issue, doer, append(projectIDs, column.ProjectID)); err != nil {
				return err
			}
		}
		return moveIssueToColumn(ctx, doer, issue, column, optional.None[int64]())
	})
}

// MoveIssueToColumn places an issue already in the project into a column, appending it
// when sorting is absent.
func MoveIssueToColumn(ctx context.Context, doer *user_model.User, issue *issues_model.Issue, column *project_model.Column, sorting optional.Option[int64]) (err error) {
	ctx, span := startColumnAssign(ctx, "move", doer, issue, column)
	defer func() { endColumnAssign(ctx, span, issue, column, err) }()
	return moveIssueToColumn(ctx, doer, issue, column, sorting)
}

func moveIssueToColumn(ctx context.Context, doer *user_model.User, issue *issues_model.Issue, column *project_model.Column, sorting optional.Option[int64]) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		position := sorting.Value()
		if !sorting.Has() {
			next, err := project_model.GetColumnIssueNextSorting(ctx, column)
			if err != nil {
				return err
			}
			position = next
		}
		return MoveIssuesOnProjectColumn(ctx, doer, column, map[int64]int64{position: issue.ID})
	})
}

// RemoveIssueFromColumn detaches the issue from the column's project, reporting a
// not-exist error when it is not in that column.
func RemoveIssueFromColumn(ctx context.Context, doer *user_model.User, issue *issues_model.Issue, column *project_model.Column) (err error) {
	ctx, span := startColumnAssign(ctx, "remove", doer, issue, column)
	defer func() { endColumnAssign(ctx, span, issue, column, err) }()
	return db.WithTx(ctx, func(ctx context.Context) error {
		exists, err := project_model.IsIssueInColumn(ctx, issue.ID, column)
		if err != nil {
			return err
		}
		if !exists {
			return util.NewNotExistErrorf("issue %d is not in column %d", issue.ID, column.ID)
		}
		projectIDs, err := issue.ProjectIDs(ctx)
		if err != nil {
			return err
		}
		remaining := util.SliceRemoveAll(projectIDs, column.ProjectID)
		return issues_model.IssueAssignOrRemoveProject(ctx, issue, doer, remaining)
	})
}

// MoveIssuesOnProjectColumn moves or keeps issues in a column and sorts them inside that column
func MoveIssuesOnProjectColumn(ctx context.Context, doer *user_model.User, column *project_model.Column, sortedIssueIDs map[int64]int64) (err error) {
	ctx, span := tracer.Start(ctx, "project_issues_column_move", trace.WithAttributes(
		attribute.Int64("project_id", column.ProjectID),
		attribute.Int64("column_id", column.ID),
		attribute.Int64("actor_id", doer.ID),
		attribute.Int("issues_requested", len(sortedIssueIDs)),
	))
	commented := 0
	defer func() {
		outcome := "done"
		if errors.Is(err, ErrIssueNotInProject) {
			outcome = "refused_not_in_project"
		} else if err != nil {
			outcome = "failed"
			failSpan(span, err)
		}
		span.SetAttributes(attribute.String("outcome", outcome), attribute.Int("column_comments_created", commented))
		if err == nil {
			setColumnMoveAfterAttrs(ctx, span, column, sortedIssueIDs)
		}
		span.End()
	}()
	return db.WithTx(ctx, func(ctx context.Context) error {
		issueIDs := make([]int64, 0, len(sortedIssueIDs))
		for _, issueID := range sortedIssueIDs {
			issueIDs = append(issueIDs, issueID)
		}
		count, err := db.GetEngine(ctx).
			Where("project_id=?", column.ProjectID).
			In("issue_id", issueIDs).
			Count(new(project_model.ProjectIssue))
		if err != nil {
			return err
		}
		span.SetAttributes(attribute.Int64("issues_in_project_found", count))
		if int(count) != len(sortedIssueIDs) {
			return ErrIssueNotInProject
		}

		issues, err := issues_model.GetIssuesByIDs(ctx, issueIDs)
		if err != nil {
			return err
		}
		if _, err := issues.LoadRepositories(ctx); err != nil {
			return err
		}

		project, err := project_model.GetProjectByID(ctx, column.ProjectID)
		if err != nil {
			return err
		}

		issuesMap := make(map[int64]*issues_model.Issue, len(issues))
		for _, issue := range issues {
			issuesMap[issue.ID] = issue
		}

		for sorting, issueID := range sortedIssueIDs {
			curIssue := issuesMap[issueID]
			if curIssue == nil {
				continue
			}

			projectColumnMap, err := curIssue.ProjectColumnMap(ctx)
			if err != nil {
				return err
			}

			projectColumnID := projectColumnMap[column.ProjectID]

			if projectColumnID != column.ID {
				// add timeline to issue
				if _, err := issues_model.CreateComment(ctx, &issues_model.CreateCommentOptions{
					Type:               issues_model.CommentTypeProjectColumn,
					Doer:               doer,
					Repo:               curIssue.Repo,
					Issue:              curIssue,
					ProjectID:          column.ProjectID,
					ProjectTitle:       project.Title,
					ProjectColumnID:    column.ID,
					ProjectColumnTitle: column.Title,
				}); err != nil {
					return err
				}
				commented++
			}

			// Update the column and sorting for this specific issue in this specific project.
			// IMPORTANT: The WHERE clause must include both issue_id AND project_id to ensure
			// that moving an issue's column in one project doesn't affect its column in other
			// projects when the issue is assigned to multiple projects.
			_, err = db.Exec(ctx, "UPDATE `project_issue` SET project_board_id=?, sorting=? WHERE issue_id=? AND project_id=?",
				column.ID, sorting, issueID, column.ProjectID)
			if err != nil {
				return err
			}
		}
		return nil
	})
}

func LoadIssuesAssigneesForProject(ctx context.Context, projectID int64) (users []*user_model.User, _ error) {
	sub := builder.Select("distinct issue_assignees.assignee_id").
		From("project_issue").Join("INNER", "issue_assignees", "project_issue.issue_id=issue_assignees.issue_id").
		Where(builder.Eq{"project_issue.project_id": projectID})
	err := db.GetEngine(ctx).Table("`user`").Where(builder.In("id", sub)).Find(&users)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(users, func(a, b *user_model.User) int { return strings.Compare(a.Name, b.Name) })
	return users, nil
}

// LoadIssuesFromProject load issues assigned to each project column inside the given project
func LoadIssuesFromProject(ctx context.Context, project *project_model.Project, opts *issues_model.IssuesOptions) (results map[int64]issues_model.IssueList, err error) {
	ctx, span := tracer.Start(ctx, "project_board_issues_load", trace.WithAttributes(attribute.Int64("project_id", project.ID)))
	var found, placed int
	defer func() {
		outcome := "done"
		if err != nil {
			outcome = "failed"
			failSpan(span, err)
		}
		span.SetAttributes(
			attribute.String("outcome", outcome),
			attribute.Int("board_issues_found", found),
			attribute.Int("board_issues_placed", placed),
		)
		span.End()
	}()
	issueList, err := issues_model.Issues(ctx, opts.Copy(func(o *issues_model.IssuesOptions) {
		o.ProjectIDs = []int64{project.ID}
		o.SortType = "project-column-sorting"
	}))
	if err != nil {
		return nil, err
	}
	found = len(issueList)
	if len(issueList) == 0 {
		// if no issue, return directly, then no need to create a default column for an empty project
		return results, nil
	}
	if err := issueList.LoadComments(ctx); err != nil {
		return nil, err
	}

	defaultColumn, err := project.MustDefaultColumn(ctx)
	if err != nil {
		return nil, err
	}

	issueColumnMap, err := issues_model.LoadProjectIssueColumnMap(ctx, project.ID, defaultColumn.ID)
	if err != nil {
		return nil, err
	}

	results = make(map[int64]issues_model.IssueList)
	for _, issue := range issueList {
		projectColumnID, ok := issueColumnMap[issue.ID]
		if !ok {
			continue
		}
		if _, ok := results[projectColumnID]; !ok {
			results[projectColumnID] = make(issues_model.IssueList, 0)
		}
		results[projectColumnID] = append(results[projectColumnID], issue)
		placed++
	}
	return results, nil
}

// LoadLinkedPullRequests returns, per issue, the pull requests referencing it that the doer can read
func LoadLinkedPullRequests(ctx context.Context, issuesMap map[int64]issues_model.IssueList, doer *user_model.User) (_ map[int64][]*issues_model.Issue, err error) {
	ctx, span := tracer.Start(ctx, "project_linked_pulls_load", trace.WithAttributes(
		attribute.Int64("actor_id", doerID(doer)),
		attribute.Bool("actor_is_admin", doer != nil && doer.IsAdmin),
	))
	var found, shown int
	privateRepos := make(map[int64]bool)
	canReadPulls := make(map[int64]bool)
	defer func() {
		outcome := "done"
		if err != nil {
			outcome = "failed"
			failSpan(span, err)
		}
		denied := 0
		for _, canRead := range canReadPulls {
			if !canRead {
				denied++
			}
		}
		span.SetAttributes(
			attribute.String("outcome", outcome),
			attribute.Int("linked_pulls_found", found),
			attribute.Int("linked_pulls_shown", shown),
			attribute.Int("linked_pull_repos_denied", denied),
			attribute.Int("linked_pull_repos_private", len(privateRepos)),
		)
		span.End()
	}()
	linkedPrsMap := make(map[int64][]*issues_model.Issue)
	for _, issuesList := range issuesMap {
		for _, issue := range issuesList {
			var referencedIDs []int64
			for _, comment := range issue.Comments {
				if comment.RefIssueID != 0 && comment.RefIsPull {
					referencedIDs = append(referencedIDs, comment.RefIssueID)
				}
			}
			if len(referencedIDs) == 0 {
				continue
			}

			linkedPrs, err := issues_model.Issues(ctx, &issues_model.IssuesOptions{
				IssueIDs: referencedIDs,
				IsPull:   optional.Some(true),
			})
			if err != nil {
				return nil, err
			}
			for _, pr := range linkedPrs {
				found++
				if pr.Repo != nil && pr.Repo.IsPrivate {
					privateRepos[pr.RepoID] = true
				}
				canRead, ok := canReadPulls[pr.RepoID]
				if !ok {
					perm, err := access_model.GetDoerRepoPermission(ctx, pr.Repo, doer)
					if err != nil {
						return nil, err
					}
					canRead = perm.CanReadIssuesOrPulls(true)
					canReadPulls[pr.RepoID] = canRead
				}
				if canRead {
					linkedPrsMap[issue.ID] = append(linkedPrsMap[issue.ID], pr)
					shown++
				}
			}
		}
	}
	return linkedPrsMap, nil
}

// NumClosedIssues return counter of closed issues assigned to a project
func loadNumClosedIssues(ctx context.Context, p *project_model.Project) error {
	cnt, err := db.GetEngine(ctx).Table("project_issue").
		Join("INNER", "issue", "project_issue.issue_id=issue.id").
		Where("project_issue.project_id=? AND issue.is_closed=?", p.ID, true).
		Cols("issue_id").
		Count()
	if err != nil {
		return err
	}
	p.NumClosedIssues = cnt
	return nil
}

// NumOpenIssues return counter of open issues assigned to a project
func loadNumOpenIssues(ctx context.Context, p *project_model.Project) error {
	cnt, err := db.GetEngine(ctx).Table("project_issue").
		Join("INNER", "issue", "project_issue.issue_id=issue.id").
		Where("project_issue.project_id=? AND issue.is_closed=?", p.ID, false).
		Cols("issue_id").
		Count()
	if err != nil {
		return err
	}
	p.NumOpenIssues = cnt
	return nil
}

func LoadIssueNumbersForProjects(ctx context.Context, projects []*project_model.Project, doer *user_model.User) (err error) {
	ctx, span := startIssueCounts(ctx, doer)
	defer func() { endIssueCounts(ctx, span, projects, err) }()
	for _, project := range projects {
		if err := loadIssueNumbersForProject(ctx, project, doer); err != nil {
			return err
		}
	}
	return nil
}

func LoadIssueNumbersForProject(ctx context.Context, project *project_model.Project, doer *user_model.User) (err error) {
	ctx, span := startIssueCounts(ctx, doer)
	defer func() { endIssueCounts(ctx, span, []*project_model.Project{project}, err) }()
	return loadIssueNumbersForProject(ctx, project, doer)
}

func startIssueCounts(ctx context.Context, doer *user_model.User) (context.Context, trace.Span) {
	return tracer.Start(ctx, "project_issue_counts_load", trace.WithAttributes(attribute.Int64("actor_id", doerID(doer))))
}

// endIssueCounts logs the counts shown beside the project's linked issues counted apart, without any visibility filter
func endIssueCounts(ctx context.Context, span trace.Span, projects []*project_model.Project, err error) {
	outcome := "done"
	if err != nil {
		outcome = "failed"
		failSpan(span, err)
	}
	var counted, links, repoCounted, repoLinks int64
	for _, p := range projects {
		n := countRows(ctx, "project_issue", "project_id = ? AND issue_id IN (SELECT id FROM issue)", p.ID)
		counted += p.NumIssues
		links += n
		if p.OwnerID == 0 {
			repoCounted += p.NumIssues
			repoLinks += n
		}
	}
	span.SetAttributes(
		attribute.String("outcome", outcome),
		attribute.Int("projects_counted", len(projects)),
		attribute.Int64("project_issues_counted", counted),
		attribute.Int64("project_issue_links", links),
		attribute.Int64("repo_project_issues_counted", repoCounted),
		attribute.Int64("repo_project_issue_links", repoLinks),
	)
	span.End()
}

func loadIssueNumbersForProject(ctx context.Context, project *project_model.Project, doer *user_model.User) error {
	// for repository project, just get the numbers
	if project.OwnerID == 0 {
		if err := loadNumClosedIssues(ctx, project); err != nil {
			return err
		}
		if err := loadNumOpenIssues(ctx, project); err != nil {
			return err
		}
		project.NumIssues = project.NumClosedIssues + project.NumOpenIssues
		return nil
	}

	if err := project.LoadOwner(ctx); err != nil {
		return err
	}

	// for user or org projects, we need to check access permissions
	opts := issues_model.IssuesOptions{
		ProjectIDs: []int64{project.ID},
		Doer:       doer,
		AllPublic:  doer == nil,
		Owner:      project.Owner,
	}

	var err error
	project.NumOpenIssues, err = issues_model.CountIssues(ctx, opts.Copy(func(o *issues_model.IssuesOptions) {
		o.IsClosed = optional.Some(false)
	}))
	if err != nil {
		return err
	}

	project.NumClosedIssues, err = issues_model.CountIssues(ctx, opts.Copy(func(o *issues_model.IssuesOptions) {
		o.IsClosed = optional.Some(true)
	}))
	if err != nil {
		return err
	}

	project.NumIssues = project.NumClosedIssues + project.NumOpenIssues

	return nil
}
