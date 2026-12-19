// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package issues

import (
	"context"
	"fmt"
	"slices"
	"sort"

	"gitea.dev/models/db"
	access_model "gitea.dev/models/perm/access"
	user_model "gitea.dev/models/user"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"xorm.io/builder"
)

// IssueLabel represents an issue-label relation.
type IssueLabel struct {
	ID      int64 `xorm:"pk autoincr"`
	IssueID int64 `xorm:"UNIQUE(s)"`
	LabelID int64 `xorm:"UNIQUE(s)"`
}

// HasIssueLabel returns true if issue has been labeled.
func HasIssueLabel(ctx context.Context, issueID, labelID int64) bool {
	has, _ := db.GetEngine(ctx).Where("issue_id = ? AND label_id = ?", issueID, labelID).Get(new(IssueLabel))
	return has
}

// newIssueLabel this function creates a new label it does not check if the label is valid for the issue
// YOU MUST CHECK THIS BEFORE THIS FUNCTION
func newIssueLabel(ctx context.Context, issue *Issue, label *Label, doer *user_model.User) (err error) {
	ctx, span := tracer.Start(ctx, "issue_label_add", trace.WithAttributes(
		attribute.Int64("issue_id", issue.ID),
		attribute.Int64("label_id", label.ID),
		attribute.Int64("actor_id", actorID(doer)),
	))
	outcome := "done"
	defer func() { endSpan(span, err, outcome) }()
	if err = setLabelWriteBefore(ctx, span, issue, label); err != nil {
		return err
	}

	if err = db.Insert(ctx, &IssueLabel{
		IssueID: issue.ID,
		LabelID: label.ID,
	}); err != nil {
		return err
	}

	if err = issue.LoadRepo(ctx); err != nil {
		return err
	}

	opts := &CreateCommentOptions{
		Type:    CommentTypeLabel,
		Doer:    doer,
		Repo:    issue.Repo,
		Issue:   issue,
		Label:   label,
		Content: "1",
	}
	if _, err = CreateComment(ctx, opts); err != nil {
		return err
	}

	issue.Labels = append(issue.Labels, label)

	if err = updateLabelCols(ctx, label, "num_issues", "num_closed_issue"); err != nil {
		return err
	}
	return setLabelWriteAfter(ctx, span, issue, label)
}

// Remove all issue labels in the given exclusive scope
func RemoveDuplicateExclusiveIssueLabels(ctx context.Context, issue *Issue, label *Label, doer *user_model.User) (err error) {
	scope := label.ExclusiveScope()
	if scope == "" {
		return nil
	}

	var toRemove []*Label
	for _, issueLabel := range issue.Labels {
		if label.ID != issueLabel.ID && issueLabel.ExclusiveScope() == scope {
			toRemove = append(toRemove, issueLabel)
		}
	}

	for _, issueLabel := range toRemove {
		if err = deleteIssueLabel(ctx, issue, issueLabel, doer); err != nil {
			return err
		}
	}

	return nil
}

// NewIssueLabel creates a new issue-label relation.
func NewIssueLabel(ctx context.Context, issue *Issue, label *Label, doer *user_model.User) (err error) {
	ctx, span := tracer.Start(ctx, "issue_labels_change", trace.WithAttributes(
		attribute.String("labels_change_mode", "add_one"),
		attribute.Int64("issue_id", issue.ID),
		attribute.Int64("label_id", label.ID),
		attribute.Int64("actor_id", actorID(doer)),
		attribute.Int64Slice("label_ids_requested", []int64{label.ID}),
	))
	outcome := "done"
	defer func() { endSpan(span, err, outcome) }()
	if err = setIssueLabelsBefore(ctx, span, issue, []int64{label.ID}); err != nil {
		return err
	}
	defer func() {
		if err == nil {
			err = setIssueLabelsAfter(ctx, span, issue, []int64{label.ID})
		}
	}()

	if HasIssueLabel(ctx, issue.ID, label.ID) {
		outcome = "skipped_already_labeled"
		return nil
	}

	return db.WithTx(ctx, func(ctx context.Context) error {
		if err = issue.LoadRepo(ctx); err != nil {
			return err
		}

		// Do NOT add invalid labels
		if issue.RepoID != label.RepoID && issue.Repo.OwnerID != label.OrgID {
			outcome = "skipped_out_of_scope"
			return nil
		}

		if err = RemoveDuplicateExclusiveIssueLabels(ctx, issue, label, doer); err != nil {
			// the label is left unadded and the caller told it succeeded, as before; the failure is still ours
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
			outcome = "failed_exclusive_cleanup"
			return nil
		}

		if err = newIssueLabel(ctx, issue, label, doer); err != nil {
			return err
		}

		issue.isLabelsLoaded = false
		issue.Labels = nil
		return issue.LoadLabels(ctx)
	})
}

// newIssueLabels add labels to an issue. It will check if the labels are valid for the issue
func newIssueLabels(ctx context.Context, issue *Issue, labels []*Label, doer *user_model.User) (err error) {
	if err = issue.LoadRepo(ctx); err != nil {
		return err
	}

	if err = issue.LoadLabels(ctx); err != nil {
		return err
	}

	for _, l := range labels {
		// Don't add already present labels and invalid labels
		if HasIssueLabel(ctx, issue.ID, l.ID) ||
			(l.RepoID != issue.RepoID && l.OrgID != issue.Repo.OwnerID) {
			continue
		}

		if err = RemoveDuplicateExclusiveIssueLabels(ctx, issue, l, doer); err != nil {
			return err
		}

		if err = newIssueLabel(ctx, issue, l, doer); err != nil {
			return fmt.Errorf("newIssueLabel: %w", err)
		}
	}

	return nil
}

// NewIssueLabels creates a list of issue-label relations.
func NewIssueLabels(ctx context.Context, issue *Issue, labels []*Label, doer *user_model.User) (err error) {
	requested := labelIDs(labels)
	ctx, span := tracer.Start(ctx, "issue_labels_change", trace.WithAttributes(
		attribute.String("labels_change_mode", "add_many"),
		attribute.Int64("issue_id", issue.ID),
		attribute.Int64("actor_id", actorID(doer)),
		attribute.Int64Slice("label_ids_requested", requested),
	))
	outcome := "done"
	defer func() { endSpan(span, err, outcome) }()

	return db.WithTx(ctx, func(ctx context.Context) error {
		if err = setIssueLabelsBefore(ctx, span, issue, requested); err != nil {
			return err
		}
		if err = newIssueLabels(ctx, issue, labels, doer); err != nil {
			return err
		}

		// reload all labels
		issue.isLabelsLoaded = false
		issue.Labels = nil
		if err = issue.LoadLabels(ctx); err != nil {
			return err
		}
		return setIssueLabelsAfter(ctx, span, issue, requested)
	})
}

func deleteIssueLabel(ctx context.Context, issue *Issue, label *Label, doer *user_model.User) (err error) {
	ctx, span := tracer.Start(ctx, "issue_label_remove", trace.WithAttributes(
		attribute.Int64("issue_id", issue.ID),
		attribute.Int64("label_id", label.ID),
		attribute.Int64("actor_id", actorID(doer)),
	))
	outcome := "done"
	defer func() { endSpan(span, err, outcome) }()
	if err = setLabelWriteBefore(ctx, span, issue, label); err != nil {
		return err
	}

	count, err := db.DeleteByBean(ctx, &IssueLabel{
		IssueID: issue.ID,
		LabelID: label.ID,
	})
	if err != nil {
		return err
	}
	span.SetAttributes(attribute.Int64("issue_labels_deleted", count))
	if count == 0 {
		outcome = "skipped_not_labeled"
		return nil
	}

	if err = issue.LoadRepo(ctx); err != nil {
		return err
	}

	opts := &CreateCommentOptions{
		Type:  CommentTypeLabel,
		Doer:  doer,
		Repo:  issue.Repo,
		Issue: issue,
		Label: label,
	}
	if _, err = CreateComment(ctx, opts); err != nil {
		return err
	}

	if err = updateLabelCols(ctx, label, "num_issues", "num_closed_issue"); err != nil {
		return err
	}
	return setLabelWriteAfter(ctx, span, issue, label)
}

func setLabelWriteBefore(ctx context.Context, span trace.Span, issue *Issue, label *Label) error {
	if err := issue.LoadRepo(ctx); err != nil {
		return err
	}
	var closed bool
	if _, err := db.GetEngine(ctx).Table("issue").Where("id = ?", issue.ID).Cols("is_closed").Get(&closed); err != nil {
		return err
	}
	stored, err := readInt64Cols(ctx, "label", label.ID, "repo_id", "org_id", "num_issues", "num_closed_issues")
	if err != nil {
		return err
	}
	span.SetAttributes(
		attribute.Int64("repo_id", issue.RepoID),
		attribute.Int64("owner_id", issue.Repo.OwnerID),
		attribute.Int64("label_repo_id", stored[0]),
		attribute.Int64("label_org_id", stored[1]),
		attribute.Bool("issue_closed_before", closed),
		attribute.Int64("label_num_issues_before", stored[2]),
		attribute.Int64("label_num_closed_issues_before", stored[3]),
	)
	return nil
}

func setLabelWriteAfter(ctx context.Context, span trace.Span, issue *Issue, label *Label) error {
	stored, err := readInt64Cols(ctx, "label", label.ID, "num_issues", "num_closed_issues")
	if err != nil {
		return err
	}
	linked, err := countRows(ctx, "issue_label", "issue_id = ? AND label_id = ?", issue.ID, label.ID)
	if err != nil {
		return err
	}
	span.SetAttributes(
		attribute.Int64("label_num_issues_after", stored[0]),
		attribute.Int64("label_num_closed_issues_after", stored[1]),
		attribute.Int64("issue_label_links_after", linked),
	)
	return nil
}

// DeleteIssueLabel deletes issue-label relation.
func DeleteIssueLabel(ctx context.Context, issue *Issue, label *Label, doer *user_model.User) error {
	if err := deleteIssueLabel(ctx, issue, label, doer); err != nil {
		return err
	}

	issue.Labels = nil
	issue.isLabelsLoaded = false
	return issue.LoadLabels(ctx)
}

// DeleteLabelsByRepoID  deletes labels of some repository
func DeleteLabelsByRepoID(ctx context.Context, repoID int64) (err error) {
	ctx, span := tracer.Start(ctx, "issues_bulk_change", trace.WithAttributes(attribute.String("bulk_change_kind", "delete_repo_labels"),
		attribute.Int64("repo_id", repoID)))
	outcome := "done"
	defer func() { endSpan(span, err, outcome) }()
	deleteCond := builder.Select("id").From("label").Where(builder.Eq{"label.repo_id": repoID})

	if _, err := db.GetEngine(ctx).In("label_id", deleteCond).
		Delete(&IssueLabel{}); err != nil {
		return err
	}

	affected, err := db.DeleteByBean(ctx, &Label{RepoID: repoID})
	if err != nil {
		return err
	}
	return setBulkResult(ctx, span, affected, "SELECT (SELECT count(*) FROM label WHERE repo_id = ?) + (SELECT count(*) FROM issue_label WHERE label_id NOT IN (SELECT id FROM label) AND issue_id IN (SELECT id FROM issue WHERE repo_id = ?))", repoID, repoID)
}

// CountOrphanedLabels return count of labels witch are broken and not accessible via ui anymore
func CountOrphanedLabels(ctx context.Context) (int64, error) {
	noref, err := db.GetEngine(ctx).Table("label").Where("repo_id=? AND org_id=?", 0, 0).Count()
	if err != nil {
		return 0, err
	}

	norepo, err := db.GetEngine(ctx).Table("label").
		Where(builder.And(
			builder.Gt{"repo_id": 0},
			builder.NotIn("repo_id", builder.Select("id").From("`repository`")),
		)).
		Count()
	if err != nil {
		return 0, err
	}

	noorg, err := db.GetEngine(ctx).Table("label").
		Where(builder.And(
			builder.Gt{"org_id": 0},
			builder.NotIn("org_id", builder.Select("id").From("`user`")),
		)).
		Count()
	if err != nil {
		return 0, err
	}

	return noref + norepo + noorg, nil
}

// DeleteOrphanedLabels delete labels witch are broken and not accessible via ui anymore
func DeleteOrphanedLabels(ctx context.Context) (err error) {
	ctx, span := tracer.Start(ctx, "issues_bulk_change", trace.WithAttributes(attribute.String("bulk_change_kind", "delete_orphaned_labels")))
	outcome := "done"
	defer func() { endSpan(span, err, outcome) }()
	deleted := int64(0)
	defer func() {
		if err == nil {
			err = setBulkResult(ctx, span, deleted, "SELECT count(*) FROM label WHERE (repo_id = 0 AND org_id = 0) OR (repo_id > 0 AND repo_id NOT IN (SELECT id FROM repository)) OR (org_id > 0 AND org_id NOT IN (SELECT id FROM `user`))")
		}
	}()
	// delete labels with no reference
	n, err := db.GetEngine(ctx).Table("label").Where("repo_id=? AND org_id=?", 0, 0).Delete(new(Label))
	if err != nil {
		return err
	}
	deleted += n

	// delete labels with none existing repos
	if n, err = db.GetEngine(ctx).
		Where(builder.And(
			builder.Gt{"repo_id": 0},
			builder.NotIn("repo_id", builder.Select("id").From("`repository`")),
		)).
		Delete(Label{}); err != nil {
		return err
	}
	deleted += n

	// delete labels with none existing orgs
	if n, err = db.GetEngine(ctx).
		Where(builder.And(
			builder.Gt{"org_id": 0},
			builder.NotIn("org_id", builder.Select("id").From("`user`")),
		)).
		Delete(Label{}); err != nil {
		return err
	}
	deleted += n

	return nil
}

// CountOrphanedIssueLabels return count of IssueLabels witch have no label behind anymore
func CountOrphanedIssueLabels(ctx context.Context) (int64, error) {
	return db.GetEngine(ctx).Table("issue_label").
		NotIn("label_id", builder.Select("id").From("label")).
		Count()
}

// DeleteOrphanedIssueLabels delete IssueLabels witch have no label behind anymore
func DeleteOrphanedIssueLabels(ctx context.Context) (err error) {
	ctx, span := tracer.Start(ctx, "issues_bulk_change", trace.WithAttributes(attribute.String("bulk_change_kind", "delete_orphaned_issue_labels")))
	outcome := "done"
	defer func() { endSpan(span, err, outcome) }()
	affected, err := db.GetEngine(ctx).
		NotIn("label_id", builder.Select("id").From("label")).
		Delete(IssueLabel{})
	if err != nil {
		return err
	}
	return setBulkResult(ctx, span, affected, "SELECT count(*) FROM issue_label WHERE label_id NOT IN (SELECT id FROM label)")
}

// CountIssueLabelWithOutsideLabels count label comments with outside label
func CountIssueLabelWithOutsideLabels(ctx context.Context) (int64, error) {
	return db.GetEngine(ctx).Where(builder.Expr("(label.org_id = 0 AND issue.repo_id != label.repo_id) OR (label.repo_id = 0 AND label.org_id != repository.owner_id)")).
		Table("issue_label").
		Join("inner", "label", "issue_label.label_id = label.id ").
		Join("inner", "issue", "issue.id = issue_label.issue_id ").
		Join("inner", "repository", "issue.repo_id = repository.id").
		Count(new(IssueLabel))
}

// FixIssueLabelWithOutsideLabels fix label comments with outside label
func FixIssueLabelWithOutsideLabels(ctx context.Context) (affected int64, err error) {
	ctx, span := tracer.Start(ctx, "issues_bulk_change", trace.WithAttributes(attribute.String("bulk_change_kind", "fix_issue_labels_outside_labels")))
	outcome := "done"
	defer func() { endSpan(span, err, outcome) }()
	defer func() {
		if err == nil {
			err = setBulkResult(ctx, span, affected, "SELECT count(*) FROM issue_label INNER JOIN label ON label.id = issue_label.label_id INNER JOIN issue ON issue.id = issue_label.issue_id INNER JOIN repository ON repository.id = issue.repo_id WHERE NOT (label.repo_id = issue.repo_id OR label.org_id = repository.owner_id)")
		}
	}()
	res, err := db.GetEngine(ctx).Exec(`DELETE FROM issue_label WHERE issue_label.id IN (
		SELECT il_too.id FROM (
			SELECT il_too_too.id
				FROM issue_label AS il_too_too
					INNER JOIN label ON il_too_too.label_id = label.id
					INNER JOIN issue on issue.id = il_too_too.issue_id
					INNER JOIN repository on repository.id = issue.repo_id
				WHERE
					(label.org_id = 0 AND issue.repo_id != label.repo_id) OR (label.repo_id = 0 AND label.org_id != repository.owner_id)
	) AS il_too )`)
	if err != nil {
		return 0, err
	}

	return res.RowsAffected()
}

// LoadLabels loads labels
func (issue *Issue) LoadLabels(ctx context.Context) (err error) {
	if !issue.isLabelsLoaded && issue.Labels == nil && issue.ID != 0 {
		issue.Labels, err = GetLabelsByIssueID(ctx, issue.ID)
		if err != nil {
			return fmt.Errorf("getLabelsByIssueID [%d]: %w", issue.ID, err)
		}
		issue.isLabelsLoaded = true
	}
	return nil
}

// GetLabelsByIssueID returns all labels that belong to given issue by ID.
func GetLabelsByIssueID(ctx context.Context, issueID int64) ([]*Label, error) {
	var labels []*Label
	return labels, db.GetEngine(ctx).Where("issue_label.issue_id = ?", issueID).
		Join("LEFT", "issue_label", "issue_label.label_id = label.id").
		Asc("label.name").
		Find(&labels)
}

func clearIssueLabels(ctx context.Context, issue *Issue, doer *user_model.User) (err error) {
	if err = issue.LoadLabels(ctx); err != nil {
		return fmt.Errorf("getLabels: %w", err)
	}

	for i := range issue.Labels {
		if err = deleteIssueLabel(ctx, issue, issue.Labels[i], doer); err != nil {
			return fmt.Errorf("removeLabel: %w", err)
		}
	}

	return nil
}

// ClearIssueLabels removes all issue labels as the given user.
// Triggers appropriate WebHooks, if any.
func ClearIssueLabels(ctx context.Context, issue *Issue, doer *user_model.User) (err error) {
	ctx, span := tracer.Start(ctx, "issue_labels_change", trace.WithAttributes(
		attribute.String("labels_change_mode", "clear"),
		attribute.Int64("issue_id", issue.ID),
		attribute.Int64("actor_id", actorID(doer)),
		attribute.Int64Slice("label_ids_requested", []int64{}),
	))
	outcome := "done"
	defer func() { endSpan(span, err, outcome) }()

	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := issue.LoadRepo(ctx); err != nil {
			return err
		} else if err = issue.LoadPullRequest(ctx); err != nil {
			return err
		}
		if err = setIssueLabelsBefore(ctx, span, issue, nil); err != nil {
			return err
		}

		perm, err := access_model.GetDoerRepoPermission(ctx, issue.Repo, doer)
		if err != nil {
			return err
		}
		canWrite := perm.CanWriteIssuesOrPulls(issue.IsPull)
		span.SetAttributes(attribute.Bool("actor_can_write_issues", canWrite))
		if !canWrite {
			outcome = "refused_no_permission"
			return ErrRepoLabelNotExist{}
		}

		if err = clearIssueLabels(ctx, issue, doer); err != nil {
			return err
		}
		return setIssueLabelsAfter(ctx, span, issue, nil)
	})
}

func labelIDs(labels []*Label) []int64 {
	ids := make([]int64, 0, len(labels))
	for _, l := range labels {
		ids = append(ids, l.ID)
	}
	return ids
}

func storedIssueLabelIDs(ctx context.Context, issueID int64) ([]int64, error) {
	ids := make([]int64, 0, 4)
	err := db.GetEngine(ctx).Table("issue_label").Where("issue_id = ?", issueID).Cols("label_id").Find(&ids)
	return ids, err
}

func setIssueLabelsBefore(ctx context.Context, span trace.Span, issue *Issue, requested []int64) error {
	if err := issue.LoadRepo(ctx); err != nil {
		return err
	}
	before, err := storedIssueLabelIDs(ctx, issue.ID)
	if err != nil {
		return err
	}
	inScope := int64(0)
	if len(requested) > 0 {
		if inScope, err = db.GetEngine(ctx).Table("label").In("id", requested).And("repo_id = ? OR org_id = ?", issue.RepoID, issue.Repo.OwnerID).Count(); err != nil {
			return err
		}
	}
	span.SetAttributes(
		attribute.Int64("repo_id", issue.RepoID),
		attribute.Int64Slice("label_ids_before", before),
		attribute.Int64("labels_requested_in_scope", inScope),
	)
	return nil
}

func setIssueLabelsAfter(ctx context.Context, span trace.Span, issue *Issue, requested []int64) error {
	after, err := storedIssueLabelIDs(ctx, issue.ID)
	if err != nil {
		return err
	}
	notRequested := int64(0)
	for _, id := range after {
		if !slices.Contains(requested, id) {
			notRequested++
		}
	}
	span.SetAttributes(
		attribute.Int64Slice("label_ids_after", after),
		attribute.Int64("labels_after_not_requested", notRequested),
	)
	return nil
}

type labelSorter []*Label

func (ts labelSorter) Len() int {
	return len([]*Label(ts))
}

func (ts labelSorter) Less(i, j int) bool {
	return []*Label(ts)[i].ID < []*Label(ts)[j].ID
}

func (ts labelSorter) Swap(i, j int) {
	[]*Label(ts)[i], []*Label(ts)[j] = []*Label(ts)[j], []*Label(ts)[i]
}

// Ensure only one label of a given scope exists, with labels at the end of the
// array getting preference over earlier ones.
func RemoveDuplicateExclusiveLabels(labels []*Label) []*Label {
	validLabels := make([]*Label, 0, len(labels))

	for i, label := range labels {
		scope := label.ExclusiveScope()
		if scope != "" {
			foundOther := false
			for _, otherLabel := range labels[i+1:] {
				if otherLabel.ExclusiveScope() == scope {
					foundOther = true
					break
				}
			}
			if foundOther {
				continue
			}
		}
		validLabels = append(validLabels, label)
	}

	return validLabels
}

// ReplaceIssueLabels removes all current labels and add new labels to the issue.
// Triggers appropriate WebHooks, if any.
func ReplaceIssueLabels(ctx context.Context, issue *Issue, labels []*Label, doer *user_model.User) (err error) {
	requested := labelIDs(labels)
	ctx, span := tracer.Start(ctx, "issue_labels_change", trace.WithAttributes(
		attribute.String("labels_change_mode", "replace"),
		attribute.Int64("issue_id", issue.ID),
		attribute.Int64("actor_id", actorID(doer)),
		attribute.Int64Slice("label_ids_requested", requested),
	))
	outcome := "done"
	defer func() { endSpan(span, err, outcome) }()

	return db.WithTx(ctx, func(ctx context.Context) error {
		if err = setIssueLabelsBefore(ctx, span, issue, requested); err != nil {
			return err
		}

		if err = issue.LoadLabels(ctx); err != nil {
			return err
		}

		labels = RemoveDuplicateExclusiveLabels(labels)

		sort.Sort(labelSorter(labels))
		sort.Sort(labelSorter(issue.Labels))

		var toAdd, toRemove []*Label

		addIndex, removeIndex := 0, 0
		for addIndex < len(labels) && removeIndex < len(issue.Labels) {
			addLabel := labels[addIndex]
			removeLabel := issue.Labels[removeIndex]
			if addLabel.ID == removeLabel.ID {
				// Silently drop invalid labels
				if removeLabel.RepoID != issue.RepoID && removeLabel.OrgID != issue.Repo.OwnerID {
					toRemove = append(toRemove, removeLabel)
				}

				addIndex++
				removeIndex++
			} else if addLabel.ID < removeLabel.ID {
				// Only add if the label is valid
				if addLabel.RepoID == issue.RepoID || addLabel.OrgID == issue.Repo.OwnerID {
					toAdd = append(toAdd, addLabel)
				}
				addIndex++
			} else {
				toRemove = append(toRemove, removeLabel)
				removeIndex++
			}
		}
		toAdd = append(toAdd, labels[addIndex:]...)
		toRemove = append(toRemove, issue.Labels[removeIndex:]...)

		if len(toAdd) > 0 {
			if err = newIssueLabels(ctx, issue, toAdd, doer); err != nil {
				return fmt.Errorf("addLabels: %w", err)
			}
		}

		for _, l := range toRemove {
			if err = deleteIssueLabel(ctx, issue, l, doer); err != nil {
				return fmt.Errorf("removeLabel: %w", err)
			}
		}

		issue.Labels = nil
		if err = issue.LoadLabels(ctx); err != nil {
			return err
		}
		return setIssueLabelsAfter(ctx, span, issue, requested)
	})
}
