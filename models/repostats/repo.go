// Copyright 2014 The Gogs Authors. All rights reserved.
// Copyright 2017 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repostats

import (
	"context"
	"strconv"
	"strings"

	"gitea.dev/models/db"
	issues_model "gitea.dev/models/issues"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/log"
	"gitea.dev/modules/util"

	_ "image/jpeg" // Needed for jpeg support

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"xorm.io/builder"
)

type repoChecker struct {
	querySQL   func(ctx context.Context) ([]int64, error)
	correctSQL func(ctx context.Context, id int64) error
	desc       string
}

func repoStatsCheck(ctx context.Context, checker *repoChecker) (outcome string) {
	_, span := tracer.Start(ctx, "repo_stats_check.counter", trace.WithAttributes(
		attribute.String("stat_name", checker.desc),
	))
	outcome = "failed"
	var err error
	var corrected, failed int64
	defer func() {
		span.SetAttributes(attribute.Int64("stat_corrected", corrected), attribute.Int64("stat_correct_failed", failed))
		if outcome == "done" {
			if left, leftErr := checker.querySQL(ctx); leftErr != nil {
				log.Error("Select %s: %v", checker.desc, leftErr)
			} else {
				span.SetAttributes(attribute.Int64("stat_mismatched_left", int64(len(left))))
			}
		}
		endSpan(span, outcome, err)
		if err != nil {
			outcome = "failed"
		}
	}()

	results, err := checker.querySQL(ctx)
	if err != nil {
		log.Error("Select %s: %v", checker.desc, err)
		return outcome
	}
	span.SetAttributes(attribute.Int64("stat_mismatched_found", int64(len(results))))
	for _, id := range results {
		select {
		case <-ctx.Done():
			log.Warn("CheckRepoStats: Cancelled before checking %s for with id=%d", checker.desc, id)
			outcome = "cancelled"
			return outcome
		default:
		}
		log.Trace("Updating %s: %d", checker.desc, id)
		if correctErr := checker.correctSQL(ctx, id); correctErr != nil {
			failed++
			err = correctErr
			log.Error("Update %s[%d]: %v", checker.desc, id, correctErr)
			continue
		}
		corrected++
	}
	if failed == 0 {
		outcome = "done"
	}
	return outcome
}

func StatsCorrectSQL(ctx context.Context, sql any, ids ...any) error {
	args := []any{sql}
	args = append(args, ids...)
	_, err := db.GetEngine(ctx).Exec(args...)
	return err
}

func repoStatsCorrectNumWatches(ctx context.Context, id int64) error {
	return StatsCorrectSQL(ctx, "UPDATE `repository` SET num_watches=(SELECT COUNT(*) FROM `watch` WHERE repo_id=? AND mode<>2) WHERE id=?", id, id)
}

func repoStatsCorrectNumStars(ctx context.Context, id int64) error {
	return StatsCorrectSQL(ctx, "UPDATE `repository` SET num_stars=(SELECT COUNT(*) FROM `star` WHERE repo_id=?) WHERE id=?", id, id)
}

func labelStatsCorrectNumIssues(ctx context.Context, id int64) error {
	return StatsCorrectSQL(ctx, "UPDATE `label` SET num_issues=(SELECT COUNT(*) FROM `issue_label` WHERE label_id=?) WHERE id=?", id, id)
}

func labelStatsCorrectNumIssuesRepo(ctx context.Context, id int64) error {
	_, err := db.GetEngine(ctx).Exec("UPDATE `label` SET num_issues=(SELECT COUNT(*) FROM `issue_label` WHERE label_id=id) WHERE repo_id=?", id)
	return err
}

func labelStatsCorrectNumClosedIssues(ctx context.Context, id int64) error {
	_, err := db.GetEngine(ctx).Exec("UPDATE `label` SET num_closed_issues=(SELECT COUNT(*) FROM `issue_label`,`issue` WHERE `issue_label`.label_id=`label`.id AND `issue_label`.issue_id=`issue`.id AND `issue`.is_closed=?) WHERE `label`.id=?", true, id)
	return err
}

func labelStatsCorrectNumClosedIssuesRepo(ctx context.Context, id int64) error {
	_, err := db.GetEngine(ctx).Exec("UPDATE `label` SET num_closed_issues=(SELECT COUNT(*) FROM `issue_label`,`issue` WHERE `issue_label`.label_id=`label`.id AND `issue_label`.issue_id=`issue`.id AND `issue`.is_closed=?) WHERE `label`.repo_id=?", true, id)
	return err
}

func milestoneStatsQueryNumIssuesSQL() string {
	sql := `
SELECT "milestone".id FROM "milestone"
WHERE (
	"milestone".num_closed_issues != (SELECT COUNT(*) FROM "issue" WHERE "issue".milestone_id="milestone".id AND "issue".is_closed=?)
	OR "milestone".num_issues != (SELECT COUNT(*) FROM "issue" WHERE "issue".milestone_id="milestone".id)
)
`
	return strings.TrimSpace(strings.ReplaceAll(sql, "\"", "`"))
}

func milestoneStatsCorrectNumIssuesRepo(ctx context.Context, id int64) error {
	e := db.GetEngine(ctx)
	results, err := e.Query(milestoneStatsQueryNumIssuesSQL()+" AND `milestone`.repo_id = ?", true, id)
	if err != nil {
		return err
	}
	for _, result := range results {
		id, _ := strconv.ParseInt(string(result["id"]), 10, 64)
		err = issues_model.UpdateMilestoneCounters(ctx, id)
		if err != nil {
			return err
		}
	}
	return nil
}

func userStatsCorrectNumRepos(ctx context.Context, id int64) error {
	return StatsCorrectSQL(ctx, "UPDATE `user` SET num_repos=(SELECT COUNT(*) FROM `repository` WHERE owner_id=?) WHERE id=?", id, id)
}

func repoStatsCorrectIssueNumComments(ctx context.Context, id int64) error {
	return StatsCorrectSQL(ctx, issues_model.UpdateIssueNumCommentsBuilder(id))
}

func repoStatsCorrectNumIssues(ctx context.Context, id int64) error {
	return repo_model.UpdateRepoIssueNumbers(ctx, id, false, false)
}

func repoStatsCorrectNumPulls(ctx context.Context, id int64) error {
	return repo_model.UpdateRepoIssueNumbers(ctx, id, true, false)
}

func repoStatsCorrectNumClosedIssues(ctx context.Context, id int64) error {
	return repo_model.UpdateRepoIssueNumbers(ctx, id, false, true)
}

func repoStatsCorrectNumClosedPulls(ctx context.Context, id int64) error {
	return repo_model.UpdateRepoIssueNumbers(ctx, id, true, true)
}

// statsQuery returns a function that queries the database for a list of IDs
// sql could be a string or a *builder.Builder
func statsQuery(sql any, args ...any) func(context.Context) ([]int64, error) {
	return func(ctx context.Context) ([]int64, error) {
		var ids []int64
		return ids, db.GetEngine(ctx).SQL(sql, args...).Find(&ids)
	}
}

// CheckRepoStats checks the repository stats
func CheckRepoStats(ctx context.Context) (err error) {
	log.Trace("Doing: CheckRepoStats")
	ctx, span := tracer.Start(ctx, "repo_stats_check")
	outcome := "failed"
	var checked, failed int
	defer func() {
		span.SetAttributes(attribute.Int("stat_counters_checked", checked), attribute.Int("stat_counters_failed", failed))
		endSpan(span, outcome, err)
	}()
	count := func(counterOutcome string) {
		checked++
		if counterOutcome == "failed" {
			failed++
		}
	}

	checkers := []*repoChecker{
		// Repository.NumWatches
		{
			statsQuery("SELECT repo.id FROM `repository` repo WHERE repo.num_watches!=(SELECT COUNT(*) FROM `watch` WHERE repo_id=repo.id AND mode<>2)"),
			repoStatsCorrectNumWatches,
			"repository count 'num_watches'",
		},
		// Repository.NumStars
		{
			statsQuery("SELECT repo.id FROM `repository` repo WHERE repo.num_stars!=(SELECT COUNT(*) FROM `star` WHERE repo_id=repo.id)"),
			repoStatsCorrectNumStars,
			"repository count 'num_stars'",
		},
		// Repository.NumIssues
		{
			statsQuery("SELECT repo.id FROM `repository` repo WHERE repo.num_issues!=(SELECT COUNT(*) FROM `issue` WHERE repo_id=repo.id AND is_pull=?)", false),
			repoStatsCorrectNumIssues,
			"repository count 'num_issues'",
		},
		// Repository.NumClosedIssues
		{
			statsQuery("SELECT repo.id FROM `repository` repo WHERE repo.num_closed_issues!=(SELECT COUNT(*) FROM `issue` WHERE repo_id=repo.id AND is_closed=? AND is_pull=?)", true, false),
			repoStatsCorrectNumClosedIssues,
			"repository count 'num_closed_issues'",
		},
		// Repository.NumPulls
		{
			statsQuery("SELECT repo.id FROM `repository` repo WHERE repo.num_pulls!=(SELECT COUNT(*) FROM `issue` WHERE repo_id=repo.id AND is_pull=?)", true),
			repoStatsCorrectNumPulls,
			"repository count 'num_pulls'",
		},
		// Repository.NumClosedPulls
		{
			statsQuery("SELECT repo.id FROM `repository` repo WHERE repo.num_closed_pulls!=(SELECT COUNT(*) FROM `issue` WHERE repo_id=repo.id AND is_closed=? AND is_pull=?)", true, true),
			repoStatsCorrectNumClosedPulls,
			"repository count 'num_closed_pulls'",
		},
		// Label.NumIssues
		{
			statsQuery("SELECT label.id FROM `label` WHERE label.num_issues!=(SELECT COUNT(*) FROM `issue_label` WHERE label_id=label.id)"),
			labelStatsCorrectNumIssues,
			"label count 'num_issues'",
		},
		// Label.NumClosedIssues
		{
			statsQuery("SELECT `label`.id FROM `label` WHERE `label`.num_closed_issues!=(SELECT COUNT(*) FROM `issue_label`,`issue` WHERE `issue_label`.label_id=`label`.id AND `issue_label`.issue_id=`issue`.id AND `issue`.is_closed=?)", true),
			labelStatsCorrectNumClosedIssues,
			"label count 'num_closed_issues'",
		},
		// Milestone.Num{,Closed}Issues
		{
			statsQuery(milestoneStatsQueryNumIssuesSQL(), true),
			issues_model.UpdateMilestoneCounters,
			"milestone count 'num_closed_issues' and 'num_issues'",
		},
		// User.NumRepos
		{
			statsQuery("SELECT `user`.id FROM `user` WHERE `user`.num_repos!=(SELECT COUNT(*) FROM `repository` WHERE owner_id=`user`.id)"),
			userStatsCorrectNumRepos,
			"user count 'num_repos'",
		},
		// Issue.NumComments
		{
			statsQuery(builder.Select("`issue`.id").From("`issue`").Where(
				builder.Neq{
					"`issue`.num_comments": builder.Select("COUNT(*)").From("`comment`").Where(
						builder.Expr("issue_id = `issue`.id").And(
							builder.In("type", issues_model.ConversationCountedCommentType()),
						),
					),
				},
			),
			),
			repoStatsCorrectIssueNumComments,
			"issue count 'num_comments'",
		},
	}
	// the fork counter below runs apart from the list
	span.SetAttributes(attribute.Int("stat_counters_total", len(checkers)+1))
	for _, checker := range checkers {
		select {
		case <-ctx.Done():
			log.Warn("CheckRepoStats: Cancelled before %s", checker.desc)
			outcome = "cancelled"
			return db.ErrCancelledf("before checking %s", checker.desc)
		default:
			count(repoStatsCheck(ctx, checker))
		}
	}

	// FIXME: use checker when stop supporting old fork repo format.
	// ***** START: Repository.NumForks *****
	count(repoStatsCheck(ctx, &repoChecker{
		statsQuery("SELECT repo.id FROM `repository` repo WHERE repo.num_forks!=(SELECT COUNT(*) FROM `repository` WHERE fork_id=repo.id)"),
		repoStatsCorrectNumForks,
		"repository count 'num_forks'",
	}))
	// ***** END: Repository.NumForks *****
	if err := ctx.Err(); err != nil {
		outcome = "cancelled"
		return db.ErrCancelledf("during repository count 'num_fork': %v", err)
	}
	outcome = util.Iif(failed > 0, "partial", "done")
	return nil
}

func repoStatsCorrectNumForks(ctx context.Context, id int64) error {
	repo, err := repo_model.GetRepositoryByID(ctx, id)
	if err != nil {
		return err
	}
	if _, err = db.GetEngine(ctx).SQL("SELECT COUNT(*) FROM `repository` WHERE fork_id=?", repo.ID).Get(&repo.NumForks); err != nil {
		return err
	}
	_, err = db.GetEngine(ctx).ID(repo.ID).Cols("num_forks").Update(repo)
	return err
}

func UpdateRepoStats(ctx context.Context, id int64) (err error) {
	repoCount := func(col string) int64 {
		return countSQL(ctx, "SELECT "+col+" FROM `repository` WHERE id = ?", id)
	}
	ctx, span := tracer.Start(ctx, "repo_counters_recalculate", trace.WithAttributes(
		attribute.Int64("repo_id", id),
		attribute.Int64("repo_num_watches_before", repoCount("num_watches")),
		attribute.Int64("repo_num_stars_before", repoCount("num_stars")),
		attribute.Int64("repo_num_issues_before", repoCount("num_issues")),
		attribute.Int64("repo_num_pulls_before", repoCount("num_pulls")),
	))
	outcome := "failed"
	defer func() {
		if err == nil {
			span.SetAttributes(
				attribute.Int64("repo_num_watches_after", repoCount("num_watches")),
				attribute.Int64("repo_watcher_rows_after", countSQL(ctx, "SELECT COUNT(*) FROM `watch` WHERE repo_id = ? AND mode <> 2", id)),
				attribute.Int64("repo_num_stars_after", repoCount("num_stars")),
				attribute.Int64("repo_star_rows_after", countSQL(ctx, "SELECT COUNT(*) FROM `star` WHERE repo_id = ?", id)),
				attribute.Int64("repo_num_issues_after", repoCount("num_issues")),
				attribute.Int64("repo_num_closed_issues_after", repoCount("num_closed_issues")),
				attribute.Int64("repo_num_pulls_after", repoCount("num_pulls")),
				attribute.Int64("repo_num_closed_pulls_after", repoCount("num_closed_pulls")),
				attribute.Int64("repo_issue_rows_after", countSQL(ctx, "SELECT COUNT(*) FROM `issue` WHERE repo_id = ? AND is_pull = ?", id, false)),
				attribute.Int64("repo_closed_issue_rows_after", countSQL(ctx, "SELECT COUNT(*) FROM `issue` WHERE repo_id = ? AND is_pull = ? AND is_closed = ?", id, false, true)),
				attribute.Int64("repo_pull_rows_after", countSQL(ctx, "SELECT COUNT(*) FROM `issue` WHERE repo_id = ? AND is_pull = ?", id, true)),
				attribute.Int64("repo_closed_pull_rows_after", countSQL(ctx, "SELECT COUNT(*) FROM `issue` WHERE repo_id = ? AND is_pull = ? AND is_closed = ?", id, true, true)),
				attribute.Int64("labels_mismatched_after", countSQL(ctx, "SELECT COUNT(*) FROM `label` WHERE repo_id = ? AND (num_issues <> (SELECT COUNT(*) FROM `issue_label` il WHERE il.label_id = `label`.id) OR num_closed_issues <> (SELECT COUNT(*) FROM `issue_label` il INNER JOIN `issue` i ON i.id = il.issue_id WHERE il.label_id = `label`.id AND i.is_closed = ?))", id, true)),
				attribute.Int64("milestones_mismatched_after", countSQL(ctx, "SELECT COUNT(*) FROM `milestone` WHERE repo_id = ? AND (num_issues <> (SELECT COUNT(*) FROM `issue` i WHERE i.milestone_id = `milestone`.id) OR num_closed_issues <> (SELECT COUNT(*) FROM `issue` i WHERE i.milestone_id = `milestone`.id AND i.is_closed = ?))", id, true)),
			)
		}
		endSpan(span, outcome, err)
	}()

	for _, f := range []func(ctx context.Context, id int64) error{
		repoStatsCorrectNumWatches,
		repoStatsCorrectNumStars,
		repoStatsCorrectNumIssues,
		repoStatsCorrectNumPulls,
		repoStatsCorrectNumClosedIssues,
		repoStatsCorrectNumClosedPulls,
		labelStatsCorrectNumIssuesRepo,
		labelStatsCorrectNumClosedIssuesRepo,
		milestoneStatsCorrectNumIssuesRepo,
	} {
		err = f(ctx, id)
		if err != nil {
			return err
		}
	}
	outcome = "done"
	return nil
}

func updateUserStarNumbers(ctx context.Context, users []user_model.User) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		for _, user := range users {
			if _, err := db.Exec(ctx, "UPDATE `user` SET num_stars=(SELECT COUNT(*) FROM `star` WHERE uid=?) WHERE id=?", user.ID, user.ID); err != nil {
				return err
			}
		}
		return nil
	})
}

// DoctorUserStarNum recalculate Stars number for all user
func DoctorUserStarNum(ctx context.Context) (err error) {
	const batchSize = 100
	ctx, span := tracer.Start(ctx, "user_star_counts_recalculate", trace.WithAttributes(
		attribute.Int64("users_total_before", countSQL(ctx, "SELECT COUNT(*) FROM `user` WHERE type = ?", 0)),
	))
	outcome := "failed"
	processed := 0
	defer func() {
		span.SetAttributes(attribute.Int("users_processed", processed))
		if err == nil {
			span.SetAttributes(attribute.Int64("users_star_mismatched_after", countSQL(ctx, "SELECT COUNT(*) FROM `user` WHERE type = ? AND num_stars <> (SELECT COUNT(*) FROM `star` WHERE star.uid = `user`.id)", 0)))
		}
		endSpan(span, outcome, err)
	}()

	for start := 0; ; start += batchSize {
		users := make([]user_model.User, 0, batchSize)
		if err = db.GetEngine(ctx).Limit(batchSize, start).Where("type = ?", 0).Cols("id").Find(&users); err != nil {
			return err
		}
		if len(users) == 0 {
			break
		}

		if err = updateUserStarNumbers(ctx, users); err != nil {
			return err
		}
		processed += len(users)
	}

	log.Debug("recalculate Stars number for all user finished")
	outcome = "done"
	return err
}
