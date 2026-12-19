// Copyright 2022 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package organization

import (
	"context"
	"fmt"
	"strings"

	"gitea.dev/models/db"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"xorm.io/builder"
)

type ErrTeamInviteAlreadyExist struct {
	TeamID int64
	Email  string
}

func IsErrTeamInviteAlreadyExist(err error) bool {
	_, ok := err.(ErrTeamInviteAlreadyExist)
	return ok
}

func (err ErrTeamInviteAlreadyExist) Error() string {
	return fmt.Sprintf("team invite already exists [team_id: %d, email: %s]", err.TeamID, err.Email)
}

func (err ErrTeamInviteAlreadyExist) Unwrap() error {
	return util.ErrAlreadyExist
}

type ErrTeamInviteNotFound struct {
	Token string
}

func IsErrTeamInviteNotFound(err error) bool {
	_, ok := err.(ErrTeamInviteNotFound)
	return ok
}

func (err ErrTeamInviteNotFound) Error() string {
	return fmt.Sprintf("team invite was not found [token: %s]", err.Token)
}

func (err ErrTeamInviteNotFound) Unwrap() error {
	return util.ErrNotExist
}

// ErrUserEmailAlreadyAdded represents a "user by email already added to team" error.
type ErrUserEmailAlreadyAdded struct {
	Email string
}

// IsErrUserEmailAlreadyAdded checks if an error is a ErrUserEmailAlreadyAdded.
func IsErrUserEmailAlreadyAdded(err error) bool {
	_, ok := err.(ErrUserEmailAlreadyAdded)
	return ok
}

func (err ErrUserEmailAlreadyAdded) Error() string {
	return fmt.Sprintf("user with email already added [email: %s]", err.Email)
}

func (err ErrUserEmailAlreadyAdded) Unwrap() error {
	return util.ErrAlreadyExist
}

// TeamInvite represents an invite to a team
type TeamInvite struct {
	ID          int64              `xorm:"pk autoincr"`
	Token       string             `xorm:"UNIQUE(token) INDEX NOT NULL DEFAULT ''"`
	InviterID   int64              `xorm:"NOT NULL DEFAULT 0"`
	OrgID       int64              `xorm:"INDEX NOT NULL DEFAULT 0"`
	TeamID      int64              `xorm:"UNIQUE(team_mail) INDEX NOT NULL DEFAULT 0"`
	Email       string             `xorm:"UNIQUE(team_mail) NOT NULL DEFAULT ''"`
	CreatedUnix timeutil.TimeStamp `xorm:"INDEX created"`
	UpdatedUnix timeutil.TimeStamp `xorm:"INDEX updated"`
}

func CreateTeamInvite(ctx context.Context, doer *user_model.User, team *Team, email string) (_ *TeamInvite, err error) {
	ctx, span := tracer.Start(ctx, "team_invite_create", trace.WithAttributes(
		attribute.Int64("org_id", team.OrgID),
		attribute.Int64("team_id", team.ID),
		attribute.Int64("actor_id", doer.ID),
	))
	outcome := "failed"
	defer func() {
		span.SetAttributes(attribute.String("outcome", outcome))
		endSpan(span, util.Iif(strings.HasPrefix(outcome, "refused"), nil, err))
	}()
	has, err := db.GetEngine(ctx).Exist(&TeamInvite{
		TeamID: team.ID,
		Email:  email,
	})
	if err != nil {
		return nil, err
	}
	if has {
		outcome = "refused_already_invited"
		return nil, ErrTeamInviteAlreadyExist{
			TeamID: team.ID,
			Email:  email,
		}
	}

	// check if the user is already a team member by email
	exist, err := db.GetEngine(ctx).
		Where(builder.Eq{
			"team_user.org_id":  team.OrgID,
			"team_user.team_id": team.ID,
			"`user`.email":      email,
		}).
		Join("INNER", "`user`", "`user`.id = team_user.uid").
		Table("team_user").
		Exist()
	if err != nil {
		return nil, err
	}

	if exist {
		outcome = "refused_already_member"
		return nil, ErrUserEmailAlreadyAdded{
			Email: email,
		}
	}

	token := util.CryptoRandomString(25)

	invite := &TeamInvite{
		Token:     token,
		InviterID: doer.ID,
		OrgID:     team.OrgID,
		TeamID:    team.ID,
		Email:     email,
	}

	if err = db.Insert(ctx, invite); err != nil {
		return invite, err
	}
	span.SetAttributes(
		attribute.Int64("team_invite_id", invite.ID),
		attribute.Int64("team_invite_token_length", int64(len(invite.Token))),
	)
	outcome = "created"
	return invite, nil
}

func RemoveInviteByID(ctx context.Context, inviteID, teamID int64) (err error) {
	ctx, span := tracer.Start(ctx, "team_invite_delete", trace.WithAttributes(
		attribute.Int64("team_invite_id", inviteID),
		attribute.Int64("team_id", teamID),
	))
	defer func() { endSpan(span, err) }()
	rows, err := db.DeleteByBean(ctx, &TeamInvite{
		ID:     inviteID,
		TeamID: teamID,
	})
	if err != nil {
		return err
	}
	left, err := db.GetEngine(ctx).Where(builder.Eq{"id": inviteID, "team_id": teamID}).Count(new(TeamInvite))
	span.SetAttributes(
		attribute.Int64("rows_deleted", rows),
		attribute.Int64("team_invite_rows_left", left),
	)
	return err
}

func GetInvitesByTeamID(ctx context.Context, teamID int64) ([]*TeamInvite, error) {
	invites := make([]*TeamInvite, 0, 10)
	return invites, db.GetEngine(ctx).
		Where("team_id=?", teamID).
		Find(&invites)
}

func GetInviteByToken(ctx context.Context, token string) (_ *TeamInvite, err error) {
	ctx, span := tracer.Start(ctx, "team_invite_lookup", trace.WithAttributes(
		attribute.Int64("team_invite_token_length", int64(len(token))),
	))
	outcome := "failed"
	defer func() {
		span.SetAttributes(attribute.String("outcome", outcome))
		endSpan(span, util.Iif(outcome == "refused_not_found", nil, err))
	}()
	invite := &TeamInvite{}

	has, err := db.GetEngine(ctx).Where("token=?", token).Get(invite)
	if err != nil {
		return nil, err
	}
	if !has {
		outcome = "refused_not_found"
		return nil, ErrTeamInviteNotFound{Token: token}
	}
	span.SetAttributes(
		attribute.Int64("team_invite_id", invite.ID),
		attribute.Int64("team_id", invite.TeamID),
		attribute.Int64("org_id", invite.OrgID),
		attribute.Bool("team_invite_token_matches", invite.Token == token),
	)
	outcome = "found"
	return invite, nil
}
