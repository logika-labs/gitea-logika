// Copyright 2025 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package issues

import (
	"context"
	"errors"
	"sort"

	"gitea.dev/models/db"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

type IssuePin struct {
	ID       int64 `xorm:"pk autoincr"`
	RepoID   int64 `xorm:"UNIQUE(s) NOT NULL"`
	IssueID  int64 `xorm:"UNIQUE(s) NOT NULL"`
	IsPull   bool  `xorm:"NOT NULL"`
	PinOrder int   `xorm:"DEFAULT 0"`
}

var ErrIssueMaxPinReached = util.NewInvalidArgumentErrorf("the max number of pinned issues has been readched")

// IsErrIssueMaxPinReached returns if the error is, that the User can't pin more Issues
func IsErrIssueMaxPinReached(err error) bool {
	return err == ErrIssueMaxPinReached
}

func init() {
	db.RegisterModel(new(IssuePin))
}

func GetIssuePin(ctx context.Context, issue *Issue) (*IssuePin, error) {
	pin := new(IssuePin)
	has, err := db.GetEngine(ctx).
		Where("repo_id = ?", issue.RepoID).
		And("issue_id = ?", issue.ID).Get(pin)
	if err != nil {
		return nil, err
	} else if !has {
		return nil, db.ErrNotExist{
			Resource: "IssuePin",
			ID:       issue.ID,
		}
	}
	return pin, nil
}

func GetIssuePinsByIssueIDs(ctx context.Context, issueIDs []int64) ([]IssuePin, error) {
	var pins []IssuePin
	if err := db.GetEngine(ctx).In("issue_id", issueIDs).Find(&pins); err != nil {
		return nil, err
	}
	return pins, nil
}

// Pin pins a Issue
func PinIssue(ctx context.Context, issue *Issue, user *user_model.User) (err error) {
	ctx, span := tracer.Start(ctx, "issue_pin_change", trace.WithAttributes(
		attribute.String("pin_change_mode", "pin"),
		attribute.Int64("issue_id", issue.ID),
		attribute.Int64("repo_id", issue.RepoID),
		attribute.Bool("issue_is_pull", issue.IsPull),
		attribute.Int64("actor_id", actorID(user)),
	))
	outcome := "done"
	defer func() { endSpan(span, err, outcome) }()
	span.SetAttributes(attribute.Int64("pins_max", int64(setting.Repository.Issue.MaxPinned)))

	return db.WithTx(ctx, func(ctx context.Context) (err error) {
		if err = setPinState(ctx, span, issue, false); err != nil {
			return err
		}
		defer func() {
			if err == nil {
				err = setPinState(ctx, span, issue, true)
			}
		}()
		pinnedIssuesNum, err := getPinnedIssuesNum(ctx, issue.RepoID, issue.IsPull)
		if err != nil {
			return err
		}

		// Check if the maximum allowed Pins reached
		if pinnedIssuesNum >= setting.Repository.Issue.MaxPinned {
			outcome = "refused_max_reached"
			return ErrIssueMaxPinReached
		}

		pinnedIssuesMaxPinOrder, err := getPinnedIssuesMaxPinOrder(ctx, issue.RepoID, issue.IsPull)
		if err != nil {
			return err
		}

		if _, err = db.GetEngine(ctx).Insert(&IssuePin{
			RepoID:   issue.RepoID,
			IssueID:  issue.ID,
			IsPull:   issue.IsPull,
			PinOrder: pinnedIssuesMaxPinOrder + 1,
		}); err != nil {
			return err
		}

		// Add the pin event to the history
		_, err = CreateComment(ctx, &CreateCommentOptions{
			Type:  CommentTypePin,
			Doer:  user,
			Repo:  issue.Repo,
			Issue: issue,
		})
		return err
	})
}

// UnpinIssue unpins a Issue
func UnpinIssue(ctx context.Context, issue *Issue, user *user_model.User) (err error) {
	ctx, span := tracer.Start(ctx, "issue_pin_change", trace.WithAttributes(
		attribute.String("pin_change_mode", "unpin"),
		attribute.Int64("issue_id", issue.ID),
		attribute.Int64("repo_id", issue.RepoID),
		attribute.Bool("issue_is_pull", issue.IsPull),
		attribute.Int64("actor_id", actorID(user)),
	))
	outcome := "done"
	defer func() { endSpan(span, err, outcome) }()

	return db.WithTx(ctx, func(ctx context.Context) (err error) {
		if err = setPinState(ctx, span, issue, false); err != nil {
			return err
		}
		defer func() {
			if err == nil {
				err = setPinState(ctx, span, issue, true)
			}
		}()
		// This sets the Pin for all Issues that come after the unpined Issue to the correct value
		cnt, err := db.GetEngine(ctx).Where("issue_id=?", issue.ID).Delete(new(IssuePin))
		if err != nil {
			return err
		}
		if cnt == 0 {
			outcome = "skipped_not_pinned"
			return nil
		}

		// Add the unpin event to the history
		_, err = CreateComment(ctx, &CreateCommentOptions{
			Type:  CommentTypeUnpin,
			Doer:  user,
			Repo:  issue.Repo,
			Issue: issue,
		})
		return err
	})
}

func getPinnedIssuesNum(ctx context.Context, repoID int64, isPull bool) (int, error) {
	var pinnedIssuesNum int
	_, err := db.GetEngine(ctx).SQL("SELECT count(pin_order) FROM issue_pin WHERE repo_id = ? AND is_pull = ?", repoID, isPull).Get(&pinnedIssuesNum)
	return pinnedIssuesNum, err
}

func getPinnedIssuesMaxPinOrder(ctx context.Context, repoID int64, isPull bool) (int, error) {
	var maxPinnedIssuesMaxPinOrder int
	_, err := db.GetEngine(ctx).SQL("SELECT max(pin_order) FROM issue_pin WHERE repo_id = ? AND is_pull = ?", repoID, isPull).Get(&maxPinnedIssuesMaxPinOrder)
	return maxPinnedIssuesMaxPinOrder, err
}

// MovePin moves a Pinned Issue to a new Position
func MovePin(ctx context.Context, issue *Issue, newPosition int) (err error) {
	ctx, span := tracer.Start(ctx, "issue_pin_change", trace.WithAttributes(
		attribute.String("pin_change_mode", "move"),
		attribute.Int64("issue_id", issue.ID),
		attribute.Int64("repo_id", issue.RepoID),
		attribute.Bool("issue_is_pull", issue.IsPull),
		attribute.Int64("actor_id", 0),
	))
	outcome := "done"
	defer func() { endSpan(span, err, outcome) }()
	span.SetAttributes(attribute.Int64("pin_order_requested", int64(newPosition)))
	if err = setPinState(ctx, span, issue, false); err != nil {
		return err
	}
	defer func() {
		if err == nil {
			err = setPinState(ctx, span, issue, true)
		}
	}()

	if newPosition < 1 {
		outcome = "refused_invalid_position"
		return errors.New("The Position can't be lower than 1")
	}

	issuePin, err := GetIssuePin(ctx, issue)
	if err != nil {
		if db.IsErrNotExist(err) {
			outcome = "refused_not_pinned"
		}
		return err
	}
	if issuePin.PinOrder == newPosition {
		outcome = "skipped_unchanged"
		return nil
	}

	return db.WithTx(ctx, func(ctx context.Context) error {
		if issuePin.PinOrder > newPosition { // move the issue to a lower position
			_, err = db.GetEngine(ctx).Exec("UPDATE issue_pin SET pin_order = pin_order + 1 WHERE repo_id = ? AND is_pull = ? AND pin_order >= ? AND pin_order < ?", issue.RepoID, issue.IsPull, newPosition, issuePin.PinOrder)
		} else { // move the issue to a higher position
			// Lower the Position of all Pinned Issue that came after the current Position
			_, err = db.GetEngine(ctx).Exec("UPDATE issue_pin SET pin_order = pin_order - 1 WHERE repo_id = ? AND is_pull = ? AND pin_order > ? AND pin_order <= ?", issue.RepoID, issue.IsPull, issuePin.PinOrder, newPosition)
		}
		if err != nil {
			return err
		}

		_, err = db.GetEngine(ctx).
			Table("issue_pin").
			Where("id = ?", issuePin.ID).
			Update(map[string]any{
				"pin_order": newPosition,
			})
		return err
	})
}

// setPinState logs the repository's stored pins of the issue's kind, and the issue's position, before or after a change.
func setPinState(ctx context.Context, span trace.Span, issue *Issue, after bool) error {
	var pins struct {
		Pins     int64
		Distinct int64
	}
	if _, err := db.GetEngine(ctx).SQL("SELECT count(*) AS pins, count(DISTINCT pin_order) AS distinct_orders FROM issue_pin WHERE repo_id = ? AND is_pull = ?", issue.RepoID, issue.IsPull).Get(&pins.Pins, &pins.Distinct); err != nil {
		return err
	}
	var order int64
	pinned, err := db.GetEngine(ctx).Table("issue_pin").Where("issue_id = ?", issue.ID).Cols("pin_order").Get(&order)
	if err != nil {
		return err
	}
	if after {
		span.SetAttributes(
			attribute.Int64("pins_after", pins.Pins),
			attribute.Int64("pin_orders_distinct_after", pins.Distinct),
			attribute.Bool("issue_pinned_after", pinned),
			attribute.Int64("pin_order_after", order),
		)
	} else {
		span.SetAttributes(
			attribute.Int64("pins_before", pins.Pins),
			attribute.Bool("issue_pinned_before", pinned),
			attribute.Int64("pin_order_before", order),
		)
	}
	return nil
}

func GetIssuePinsByRepoID(ctx context.Context, repoID int64, isPull bool) ([]*IssuePin, error) {
	var pins []*IssuePin
	if err := db.GetEngine(ctx).Where("repo_id = ? AND is_pull = ?", repoID, isPull).Find(&pins); err != nil {
		return nil, err
	}
	return pins, nil
}

// GetPinnedIssues returns the pinned Issues for the given Repo and type
func GetPinnedIssues(ctx context.Context, repoID int64, isPull bool) (IssueList, error) {
	issuePins, err := GetIssuePinsByRepoID(ctx, repoID, isPull)
	if err != nil {
		return nil, err
	}
	if len(issuePins) == 0 {
		return IssueList{}, nil
	}
	ids := make([]int64, 0, len(issuePins))
	for _, pin := range issuePins {
		ids = append(ids, pin.IssueID)
	}

	issues := make(IssueList, 0, len(ids))
	if err := db.GetEngine(ctx).In("id", ids).Find(&issues); err != nil {
		return nil, err
	}
	for _, issue := range issues {
		for _, pin := range issuePins {
			if pin.IssueID == issue.ID {
				issue.PinOrder = pin.PinOrder
				break
			}
		}
		if (!setting.IsProd || setting.IsInTesting) && issue.PinOrder == 0 {
			panic("It should not happen that a pinned Issue has no PinOrder")
		}
	}
	sort.Slice(issues, func(i, j int) bool {
		return issues[i].PinOrder < issues[j].PinOrder
	})

	if err = issues.LoadAttributes(ctx); err != nil {
		return nil, err
	}

	return issues, nil
}

// IsNewPinAllowed returns if a new Issue or Pull request can be pinned
func IsNewPinAllowed(ctx context.Context, repoID int64, isPull bool) (bool, error) {
	var maxPin int
	_, err := db.GetEngine(ctx).SQL("SELECT COUNT(pin_order) FROM issue_pin WHERE repo_id = ? AND is_pull = ?", repoID, isPull).Get(&maxPin)
	if err != nil {
		return false, err
	}

	return maxPin < setting.Repository.Issue.MaxPinned, nil
}
