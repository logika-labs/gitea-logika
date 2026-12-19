// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package auth

import (
	"testing"

	auth_model "gitea.dev/models/auth"
	"gitea.dev/models/unittest"
	user_model "gitea.dev/models/user"
	"gitea.dev/services/auth/source/oauth2"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDeleteSource(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())

	source := &auth_model.Source{
		Type:     auth_model.OAuth2,
		Name:     "delete-me",
		IsActive: true,
		Cfg:      &oauth2.Source{Provider: "gitea", ClientID: "id", ClientSecret: "secret"},
	}
	require.NoError(t, auth_model.CreateSource(t.Context(), source))
	require.NoError(t, oauth2.ResetOAuth2(t.Context()))
	assert.True(t, oauth2.IsProviderRegistered(source.Name))

	used := &auth_model.Source{
		Type: auth_model.OAuth2,
		Name: "in-use",
		Cfg:  &oauth2.Source{Provider: "gitea", ClientID: "id", ClientSecret: "secret"},
	}
	require.NoError(t, auth_model.CreateSource(t.Context(), used))
	require.NoError(t, user_model.CreateUser(t.Context(), &user_model.User{
		Name: "source-user", Email: "source-user@example.com", LoginType: auth_model.OAuth2, LoginSource: used.ID, LoginName: "source-user",
	}, &user_model.Meta{}))
	assert.True(t, auth_model.IsErrSourceInUse(DeleteSource(t.Context(), used)))

	require.NoError(t, DeleteSource(t.Context(), source))
	assert.False(t, oauth2.IsProviderRegistered(source.Name))
	unittest.AssertNotExistsBean(t, &auth_model.Source{ID: source.ID})
}
