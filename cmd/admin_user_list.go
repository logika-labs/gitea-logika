// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"context"
	"fmt"
	"os"
	"text/tabwriter"

	"gitea.dev/models/db"
	user_model "gitea.dev/models/user"

	"github.com/urfave/cli/v3"
	"go.opentelemetry.io/otel/trace"
	"xorm.io/builder"
)

func newUserListCommand() *cli.Command {
	return &cli.Command{
		Name:   "list",
		Usage:  "List users",
		Action: withCommandSpan(runListUsers),
		Flags: []cli.Flag{
			&cli.BoolFlag{
				Name:  "admin",
				Usage: "List only admin users",
			},
		},
	}
}

func runListUsers(ctx context.Context, c *cli.Command) error {
	if err := initDB(ctx); err != nil {
		return err
	}

	users, err := user_model.GetAllUsersForAdminListing(ctx)
	if err != nil {
		return err
	}

	w := tabwriter.NewWriter(os.Stdout, 5, 0, 1, ' ', 0)

	listed := 0
	defer func() { setRowsListed(ctx, int64(listed), countUsersForListing(ctx, c.IsSet("admin"))) }()
	if c.IsSet("admin") {
		fmt.Fprintf(w, "ID\tUsername\tEmail\tIsActive\tType\n")
		for _, u := range users {
			if u.IsAdmin {
				listed++
				fmt.Fprintf(w, "%d\t%s\t%s\t%t\t%s\n", u.ID, u.Name, u.Email, u.IsActive, u.Type.DisplayName())
			}
		}
	} else {
		twofa := user_model.UserList(users).GetTwoFaStatus(ctx)
		fmt.Fprintf(w, "ID\tUsername\tEmail\tIsActive\tIsAdmin\t2FA\tType\n")
		for _, u := range users {
			listed++
			fmt.Fprintf(w, "%d\t%s\t%s\t%t\t%t\t%t\t%s\n", u.ID, u.Name, u.Email, u.IsActive, u.IsAdmin, twofa[u.ID], u.Type.DisplayName())
		}
	}

	w.Flush()
	return nil
}

// countUsersForListing counts what the listing promises apart from its query: every account but organizations, or only admins
func countUsersForListing(ctx context.Context, adminsOnly bool) int64 {
	cond := builder.Neq{"type": user_model.UserTypeOrganization}
	sess := db.GetEngine(ctx).Where(cond)
	if adminsOnly {
		sess = sess.And("is_admin = ?", true)
	}
	n, err := sess.Count(new(user_model.User))
	if err != nil {
		trace.SpanFromContext(ctx).RecordError(err)
		return -1
	}
	return n
}
