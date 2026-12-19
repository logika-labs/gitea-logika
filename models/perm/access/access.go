// Copyright 2014 The Gogs Authors. All rights reserved.
// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package access

import (
	"context"
	"fmt"

	"gitea.dev/models/db"
	"gitea.dev/models/organization"
	"gitea.dev/models/perm"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/structs"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"xorm.io/builder"
)

// Access represents the highest access level of a user to the repository. The only access type
// that is not in this table is the real owner of a repository. In case of an organization
// repository, the members of the owners team are in this table.
type Access struct {
	ID     int64 `xorm:"pk autoincr"`
	UserID int64 `xorm:"UNIQUE(s)"`
	RepoID int64 `xorm:"UNIQUE(s) INDEX"`
	Mode   perm.AccessMode
}

func init() {
	db.RegisterModel(new(Access))
}

// modeByOwnerAndAccess returns the access mode of a user to a repository,
// considering: the repository's owner (visibility and doer restriction), any explicit "access" records.
func modeByOwnerAndAccess(ctx context.Context, user *user_model.User, repo *repo_model.Repository) (perm.AccessMode, error) {
	mode := perm.AccessModeNone
	var userID int64
	restricted := false

	if user != nil {
		userID = user.ID
		restricted = user.IsRestricted
	}

	if err := repo.LoadOwner(ctx); err != nil {
		return mode, err
	}

	repoIsFullyPublic := !setting.Service.RequireSignInViewStrict && repo.Owner.Visibility == structs.VisibleTypePublic && !repo.IsPrivate
	if (restricted && repoIsFullyPublic) || (!restricted && !repo.IsPrivate) {
		mode = perm.AccessModeRead
	}

	if userID == 0 {
		return mode, nil
	}

	if userID == repo.OwnerID {
		return perm.AccessModeOwner, nil
	}

	a, exist, err := db.Get[Access](ctx, builder.Eq{"user_id": userID, "repo_id": repo.ID})
	if err != nil {
		return mode, err
	} else if !exist {
		return mode, nil
	}
	return a.Mode, nil
}

type userAccess struct {
	User *user_model.User
	Mode perm.AccessMode
}

// updateUserAccess updates an access map so that user has at least mode
func updateUserAccess(accessMap map[int64]*userAccess, user *user_model.User, mode perm.AccessMode) {
	if ua, ok := accessMap[user.ID]; ok {
		ua.Mode = max(ua.Mode, mode)
	} else {
		accessMap[user.ID] = &userAccess{User: user, Mode: mode}
	}
}

// refreshAccesses updates the repository's access records in the database by comparing the provided accessMap
// with existing records. It minimizes DB operations by performing selective inserts, updates, and deletes
// instead of removing all existing records and re-adding them.
func refreshAccesses(ctx context.Context, repo *repo_model.Repository, accessMap map[int64]*userAccess) (err error) {
	span := trace.SpanFromContext(ctx)
	minModeToKeep := perm.AccessModeRead
	if err := repo.LoadOwner(ctx); err != nil {
		return fmt.Errorf("LoadOwner: %w", err)
	}

	// If the repo isn't private and isn't owned by an organization,
	// increase the minMode to Write.
	if !repo.IsPrivate && !repo.Owner.IsOrganization() {
		minModeToKeep = perm.AccessModeWrite
	}

	// Query existing accesses for cross-comparison
	var existingAccesses []Access
	if err := db.GetEngine(ctx).Where(builder.Eq{"repo_id": repo.ID}).Find(&existingAccesses); err != nil {
		return fmt.Errorf("find existing accesses: %w", err)
	}
	existingMap := make(map[int64]perm.AccessMode, len(existingAccesses))
	for _, a := range existingAccesses {
		existingMap[a.UserID] = a.Mode
	}

	var toDelete []int64
	var toInsert, toUpdate []Access
	wanted := 0

	// Determine changes
	for userID, ua := range accessMap {
		if ua.Mode < minModeToKeep && !ua.User.IsRestricted {
			// No explicit access record needed (handled by default permissions, e.g., public repo access)
			if _, exists := existingMap[userID]; exists {
				toDelete = append(toDelete, userID)
			}
		} else {
			wanted++
			desiredMode := ua.Mode
			if existingMode, exists := existingMap[userID]; exists {
				if existingMode != desiredMode {
					toUpdate = append(toUpdate, Access{UserID: userID, RepoID: repo.ID, Mode: desiredMode})
				}
			} else {
				toInsert = append(toInsert, Access{UserID: userID, RepoID: repo.ID, Mode: desiredMode})
			}
		}
		delete(existingMap, userID)
	}

	// Remaining in existingMap should be deleted
	for userID := range existingMap {
		toDelete = append(toDelete, userID)
	}

	// Execute deletions
	if len(toDelete) > 0 {
		if _, err = db.GetEngine(ctx).In("user_id", toDelete).And("repo_id = ?", repo.ID).Delete(&Access{}); err != nil {
			return fmt.Errorf("delete accesses: %w", err)
		}
	}

	// Execute updates
	for _, u := range toUpdate {
		if _, err = db.GetEngine(ctx).Where("user_id = ? AND repo_id = ?", u.UserID, repo.ID).Cols("mode").Update(&Access{Mode: u.Mode}); err != nil {
			return fmt.Errorf("update access for user %d: %w", u.UserID, err)
		}
	}

	// Execute insertions
	if len(toInsert) > 0 {
		if err = db.Insert(ctx, toInsert); err != nil {
			return fmt.Errorf("insert new accesses: %w", err)
		}
	}

	rowsAfter, err := db.GetEngine(ctx).Where(builder.Eq{"repo_id": repo.ID}).Count(new(Access))
	if err != nil {
		return fmt.Errorf("count accesses: %w", err)
	}
	span.SetAttributes(
		attribute.Int64("access_rows_before", int64(len(existingAccesses))),
		attribute.Int64("access_rows_wanted", int64(wanted)),
		attribute.Int64("access_rows_inserted", int64(len(toInsert))),
		attribute.Int64("access_rows_updated", int64(len(toUpdate))),
		attribute.Int64("access_rows_deleted", int64(len(toDelete))),
		attribute.Int64("access_rows_after", rowsAfter),
	)
	return nil
}

// refreshCollaboratorAccesses retrieves repository collaborations with their access modes.
func refreshCollaboratorAccesses(ctx context.Context, repoID int64, accessMap map[int64]*userAccess) error {
	collaborators, _, err := repo_model.GetCollaborators(ctx, &repo_model.FindCollaborationOptions{RepoID: repoID})
	if err != nil {
		return fmt.Errorf("GetCollaborators: %w", err)
	}
	for _, c := range collaborators {
		if c.User.IsGhost() {
			continue
		}
		updateUserAccess(accessMap, c.User, c.Collaboration.Mode)
	}
	return nil
}

// RecalculateTeamAccesses recalculates new accesses for teams of an organization
// except the team whose ID is given. It is used to assign a team ID when
// remove repository from that team.
func RecalculateTeamAccesses(ctx context.Context, repo *repo_model.Repository, ignTeamID int64) (err error) {
	ctx, span := tracer.Start(ctx, "repo_access_recalculate", trace.WithAttributes(
		attribute.Int64("repo_id", repo.ID),
		attribute.Int64("owner_id", repo.OwnerID),
		attribute.Bool("repo_is_private", repo.IsPrivate),
		attribute.Bool("owner_is_org", true),
		attribute.Int64("team_id_ignored", ignTeamID),
	))
	defer func() { endSpan(span, err) }()
	accessMap := make(map[int64]*userAccess, 20)

	if err = repo.LoadOwner(ctx); err != nil {
		return err
	} else if !repo.Owner.IsOrganization() {
		return fmt.Errorf("owner is not an organization: %d", repo.OwnerID)
	}

	if err = refreshCollaboratorAccesses(ctx, repo.ID, accessMap); err != nil {
		return fmt.Errorf("refreshCollaboratorAccesses: %w", err)
	}

	teams, err := organization.FindOrgTeams(ctx, repo.Owner.ID)
	if err != nil {
		return err
	}

	ownerTeamMembers := 0
	defer func() { span.SetAttributes(attribute.Int64("owner_team_member_count", int64(ownerTeamMembers))) }()
	for _, t := range teams {
		if t.ID == ignTeamID {
			continue
		}

		// Owner team gets owner access, and skip for teams that do not
		// have relations with repository.
		if t.IsOwnerTeam() {
			t.AccessMode = perm.AccessModeOwner
		} else if !organization.HasTeamRepo(ctx, t.OrgID, t.ID, repo.ID) {
			continue
		}

		if err = t.LoadMembers(ctx); err != nil {
			return fmt.Errorf("getMembers '%d': %w", t.ID, err)
		}
		if t.IsOwnerTeam() {
			ownerTeamMembers = len(t.Members)
		}
		for _, m := range t.Members {
			updateUserAccess(accessMap, m, t.AccessMode)
		}
	}

	return refreshAccesses(ctx, repo, accessMap)
}

// RecalculateUserAccess recalculates new access for a single user
// Usable if we know access only affected one user
func RecalculateUserAccess(ctx context.Context, repo *repo_model.Repository, uid int64) (err error) {
	ctx, span := tracer.Start(ctx, "repo_access_user_recalculate", trace.WithAttributes(
		attribute.Int64("repo_id", repo.ID),
		attribute.Int64("owner_id", repo.OwnerID),
		attribute.Int64("user_id", uid),
		attribute.Bool("repo_is_private", repo.IsPrivate),
	))
	defer func() { endSpan(span, err) }()
	minMode := perm.AccessModeRead
	if !repo.IsPrivate {
		minMode = perm.AccessModeWrite
	}

	accessMode := perm.AccessModeNone
	e := db.GetEngine(ctx)
	collaborator, err := repo_model.GetCollaboration(ctx, repo.ID, uid)
	if err != nil {
		return err
	} else if collaborator != nil {
		accessMode = collaborator.Mode
		span.SetAttributes(attribute.Int64("collaborator_access_mode", int64(collaborator.Mode)))
	}

	if err = repo.LoadOwner(ctx); err != nil {
		return err
	} else if repo.Owner.IsOrganization() {
		var teams []organization.Team
		if err := e.Join("INNER", "team_repo", "team_repo.team_id = team.id").
			Join("INNER", "team_user", "team_user.team_id = team.id").
			Where("team.org_id = ?", repo.OwnerID).
			And("team_repo.repo_id=?", repo.ID).
			And("team_user.uid=?", uid).
			Find(&teams); err != nil {
			return err
		}

		teamMaxMode := perm.AccessModeNone
		for _, t := range teams {
			teamMaxMode = max(teamMaxMode, t.AccessMode)
			if t.IsOwnerTeam() {
				t.AccessMode = perm.AccessModeOwner
			}

			accessMode = max(accessMode, t.AccessMode)
		}
		span.SetAttributes(attribute.Int64("team_max_access_mode", int64(teamMaxMode)), attribute.Int("team_count", len(teams)))
	}

	before, _, err := db.Get[Access](ctx, builder.Eq{"repo_id": repo.ID, "user_id": uid})
	if err != nil {
		return err
	}
	// Delete old user accesses and insert new one for repository.
	if _, err = e.Delete(&Access{RepoID: repo.ID, UserID: uid}); err != nil {
		return fmt.Errorf("delete old user accesses: %w", err)
	} else if accessMode >= minMode {
		if err = db.Insert(ctx, &Access{RepoID: repo.ID, UserID: uid, Mode: accessMode}); err != nil {
			return fmt.Errorf("insert new user accesses: %w", err)
		}
	}
	after, _, err := db.Get[Access](ctx, builder.Eq{"repo_id": repo.ID, "user_id": uid})
	if err != nil {
		return err
	}
	var modeBefore, modeAfter perm.AccessMode
	if before != nil {
		modeBefore = before.Mode
	}
	if after != nil {
		modeAfter = after.Mode
	}
	span.SetAttributes(
		attribute.Int64("access_mode_before", int64(modeBefore)),
		attribute.Int64("access_mode_after", int64(modeAfter)),
	)
	return nil
}

// RecalculateAccesses recalculates all accesses for repository.
func RecalculateAccesses(ctx context.Context, repo *repo_model.Repository) (err error) {
	if repo.Owner.IsOrganization() {
		return RecalculateTeamAccesses(ctx, repo, 0)
	}
	ctx, span := tracer.Start(ctx, "repo_access_recalculate", trace.WithAttributes(
		attribute.Int64("repo_id", repo.ID),
		attribute.Int64("owner_id", repo.OwnerID),
		attribute.Bool("repo_is_private", repo.IsPrivate),
		attribute.Bool("owner_is_org", false),
	))
	defer func() { endSpan(span, err) }()

	accessMap := make(map[int64]*userAccess, 20)
	if err := refreshCollaboratorAccesses(ctx, repo.ID, accessMap); err != nil {
		return fmt.Errorf("refreshCollaboratorAccesses: %w", err)
	}
	return refreshAccesses(ctx, repo, accessMap)
}
