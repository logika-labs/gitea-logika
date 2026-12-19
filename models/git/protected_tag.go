// Copyright 2021 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package git

import (
	"context"
	"regexp"
	"slices"
	"strings"

	"gitea.dev/models/db"
	"gitea.dev/models/organization"
	"gitea.dev/modules/glob"
	"gitea.dev/modules/log"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"xorm.io/builder"
)

// ProtectedTag struct
type ProtectedTag struct {
	ID               int64 `xorm:"pk autoincr"`
	RepoID           int64
	NamePattern      string
	RegexPattern     *regexp.Regexp `xorm:"-"`
	GlobPattern      glob.Glob      `xorm:"-"`
	AllowlistUserIDs []int64        `xorm:"JSON TEXT"`
	AllowlistTeamIDs []int64        `xorm:"JSON TEXT"`

	CreatedUnix timeutil.TimeStamp `xorm:"created"`
	UpdatedUnix timeutil.TimeStamp `xorm:"updated"`
}

func init() {
	db.RegisterModel(new(ProtectedTag))
}

// EnsureCompiledPattern ensures the glob pattern is compiled
func (pt *ProtectedTag) EnsureCompiledPattern() error {
	if pt.RegexPattern != nil || pt.GlobPattern != nil {
		return nil
	}

	var err error
	if len(pt.NamePattern) >= 2 && strings.HasPrefix(pt.NamePattern, "/") && strings.HasSuffix(pt.NamePattern, "/") {
		pt.RegexPattern, err = regexp.Compile(pt.NamePattern[1 : len(pt.NamePattern)-1])
	} else {
		pt.GlobPattern, err = glob.Compile(pt.NamePattern)
	}
	return err
}

func (pt *ProtectedTag) matchString(name string) bool {
	if pt.RegexPattern != nil {
		return pt.RegexPattern.MatchString(name)
	}
	return pt.GlobPattern.Match(name)
}

// InsertProtectedTag inserts a protected tag to database
func InsertProtectedTag(ctx context.Context, pt *ProtectedTag) (err error) {
	ctx, span := startProtectedTagWrite(ctx, pt, "insert")
	defer func() { endProtectedTagWrite(ctx, span, pt, err) }()
	_, err = db.GetEngine(ctx).Insert(pt)
	return err
}

// UpdateProtectedTag updates the protected tag
func UpdateProtectedTag(ctx context.Context, pt *ProtectedTag) (err error) {
	ctx, span := startProtectedTagWrite(ctx, pt, "update")
	defer func() { endProtectedTagWrite(ctx, span, pt, err) }()
	_, err = db.GetEngine(ctx).ID(pt.ID).AllCols().Update(pt)
	return err
}

// DeleteProtectedTag deletes a protected tag by ID
func DeleteProtectedTag(ctx context.Context, pt *ProtectedTag) (err error) {
	ctx, span := startProtectedTagWrite(ctx, pt, "delete")
	defer func() { endProtectedTagWrite(ctx, span, pt, err) }()
	_, err = db.GetEngine(ctx).ID(pt.ID).Delete(&ProtectedTag{})
	return err
}

func startProtectedTagWrite(ctx context.Context, pt *ProtectedTag, op string) (context.Context, trace.Span) {
	return tracer.Start(ctx, "protected_tag_write", trace.WithAttributes(
		attribute.Int64("repo_id", pt.RepoID),
		attribute.String("protected_tag_op", op),
		attribute.String("protected_tag_pattern_requested", pt.NamePattern),
		attribute.Int64Slice("allowlist_user_ids_requested", pt.AllowlistUserIDs),
	))
}

func endProtectedTagWrite(ctx context.Context, span trace.Span, pt *ProtectedTag, err error) {
	if err == nil {
		stored, has, getErr := db.GetByID[ProtectedTag](ctx, pt.ID)
		switch {
		case getErr != nil:
			log.Error("GetByID[ProtectedTag]: %v", getErr)
		case has:
			span.SetAttributes(
				attribute.Bool("protected_tag_exists_after", true),
				attribute.String("protected_tag_pattern_after", stored.NamePattern),
				attribute.Int64Slice("allowlist_user_ids_after", stored.AllowlistUserIDs),
			)
		default:
			span.SetAttributes(attribute.Bool("protected_tag_exists_after", false))
		}
	}
	endSpan(span, "done", err)
}

// IsUserAllowedModifyTag returns true if the user is allowed to modify the tag
func IsUserAllowedModifyTag(ctx context.Context, pt *ProtectedTag, userID int64) (bool, error) {
	if slices.Contains(pt.AllowlistUserIDs, userID) {
		return true, nil
	}

	if len(pt.AllowlistTeamIDs) == 0 {
		return false, nil
	}

	in, err := organization.IsUserInTeams(ctx, userID, pt.AllowlistTeamIDs)
	if err != nil {
		return false, err
	}
	return in, nil
}

// GetProtectedTags gets all protected tags of the repository
func GetProtectedTags(ctx context.Context, repoID int64) ([]*ProtectedTag, error) {
	tags := make([]*ProtectedTag, 0)
	return tags, db.GetEngine(ctx).Find(&tags, &ProtectedTag{RepoID: repoID})
}

// GetProtectedTagByID gets the protected tag with the specific id
func GetProtectedTagByID(ctx context.Context, id int64) (*ProtectedTag, error) {
	tag := new(ProtectedTag)
	has, err := db.GetEngine(ctx).ID(id).Get(tag)
	if err != nil {
		return nil, err
	}
	if !has {
		return nil, nil //nolint:nilnil // return nil to indicate that the object does not exist
	}
	return tag, nil
}

// GetProtectedTagByNamePattern gets protected tag by name_pattern
func GetProtectedTagByNamePattern(ctx context.Context, repoID int64, pattern string) (*ProtectedTag, error) {
	tag, has, err := db.Get[ProtectedTag](ctx, builder.Eq{"name_pattern": pattern, "repo_id": repoID})
	if err != nil {
		return nil, err
	}
	if !has {
		return nil, nil //nolint:nilnil // return nil to indicate that the object does not exist
	}
	return tag, nil
}

// IsUserAllowedToControlTag checks if a user can control the specific tag.
// It returns true if the tag name is not protected or the user is allowed to control it.
func IsUserAllowedToControlTag(ctx context.Context, tags []*ProtectedTag, tagName string, userID int64) (isAllowed bool, err error) {
	var repoID int64
	patterns := make([]string, 0, len(tags))
	for _, tag := range tags {
		repoID = tag.RepoID
		patterns = append(patterns, tag.NamePattern)
	}
	ctx, span := tracer.Start(ctx, "protected_tag_check", trace.WithAttributes(
		attribute.Int64("repo_id", repoID),
		attribute.String("tag_name", tagName),
		attribute.Int64("actor_id", userID),
		attribute.StringSlice("protected_tag_patterns", patterns),
	))
	var matchedPatterns []string
	var allowlistUserIDs, allowlistTeamIDs []int64
	defer func() {
		if err == nil && len(allowlistTeamIDs) > 0 {
			inTeam, teamErr := organization.IsUserInTeams(ctx, userID, allowlistTeamIDs)
			if teamErr != nil {
				log.Error("IsUserInTeams: %v", teamErr)
			} else {
				span.SetAttributes(attribute.Bool("actor_in_allowlist_team", inTeam))
			}
		}
		span.SetAttributes(
			attribute.StringSlice("protected_tag_patterns_matched", matchedPatterns),
			attribute.Int64Slice("allowlist_user_ids", allowlistUserIDs),
		)
		endSpan(span, util.Iif(isAllowed, "allowed", "refused"), err)
	}()

	isAllowed = true
	for _, tag := range tags {
		err := tag.EnsureCompiledPattern()
		if err != nil {
			return false, err
		}

		if !tag.matchString(tagName) {
			continue
		}
		matchedPatterns = append(matchedPatterns, tag.NamePattern)
		allowlistUserIDs = append(allowlistUserIDs, tag.AllowlistUserIDs...)
		allowlistTeamIDs = append(allowlistTeamIDs, tag.AllowlistTeamIDs...)

		isAllowed, err = IsUserAllowedModifyTag(ctx, tag, userID)
		if err != nil {
			return false, err
		}
		if isAllowed {
			break
		}
	}

	return isAllowed, nil
}
