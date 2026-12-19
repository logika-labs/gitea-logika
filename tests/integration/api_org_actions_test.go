// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package integration

import (
	"fmt"
	"net/http"
	"testing"

	auth_model "gitea.dev/models/auth"
	api "gitea.dev/modules/structs"
	"gitea.dev/tests"
)

func TestAPIOrgActionsSecretsVariables(t *testing.T) {
	defer tests.PrepareTestEnv(t)()

	token := getUserToken(t, "user2", auth_model.AccessTokenScopeWriteOrganization)

	MakeRequest(t, NewRequestWithJSON(t, "PUT", "/api/v1/orgs/org3/actions/secrets/ORG_SECRET", api.CreateOrUpdateSecretOption{Data: "s"}).AddTokenAuth(token), http.StatusCreated)
	MakeRequest(t, NewRequestWithJSON(t, "PUT", "/api/v1/orgs/org3/actions/secrets/ORG_SECRET", api.CreateOrUpdateSecretOption{Data: "t"}).AddTokenAuth(token), http.StatusNoContent)
	MakeRequest(t, NewRequest(t, "GET", "/api/v1/orgs/org3/actions/secrets").AddTokenAuth(token), http.StatusOK)
	MakeRequest(t, NewRequest(t, "DELETE", "/api/v1/orgs/org3/actions/secrets/ORG_SECRET").AddTokenAuth(token), http.StatusNoContent)
	MakeRequest(t, NewRequest(t, "DELETE", "/api/v1/orgs/org3/actions/secrets/ORG_SECRET").AddTokenAuth(token), http.StatusNotFound)

	MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/orgs/org3/actions/variables/ORG_VAR", api.CreateVariableOption{Value: "v"}).AddTokenAuth(token), http.StatusCreated)
	MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/orgs/org3/actions/variables/ORG_VAR", api.CreateVariableOption{Value: "v"}).AddTokenAuth(token), http.StatusConflict)
	MakeRequest(t, NewRequestWithJSON(t, "PUT", "/api/v1/orgs/org3/actions/variables/ORG_VAR", api.UpdateVariableOption{Name: "ORG_VAR2", Value: "w"}).AddTokenAuth(token), http.StatusNoContent)
	MakeRequest(t, NewRequest(t, "GET", "/api/v1/orgs/org3/actions/variables/ORG_VAR2").AddTokenAuth(token), http.StatusOK)
	MakeRequest(t, NewRequest(t, "GET", "/api/v1/orgs/org3/actions/variables").AddTokenAuth(token), http.StatusOK)
	MakeRequest(t, NewRequest(t, "DELETE", "/api/v1/orgs/org3/actions/variables/ORG_VAR2").AddTokenAuth(token), http.StatusNoContent)
	MakeRequest(t, NewRequest(t, "DELETE", "/api/v1/orgs/org3/actions/variables/ORG_VAR2").AddTokenAuth(token), http.StatusNotFound)
}

func TestAPIAdminUserBadges(t *testing.T) {
	defer tests.PrepareTestEnv(t)()

	token := getUserToken(t, "user1", auth_model.AccessTokenScopeWriteAdmin)

	MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/admin/users/user2/badges", api.UserBadgeOption{BadgeSlugs: []string{"badge1"}}).AddTokenAuth(token), http.StatusNoContent)
	MakeRequest(t, NewRequest(t, "GET", "/api/v1/admin/users/user2/badges").AddTokenAuth(token), http.StatusOK)
	MakeRequest(t, NewRequestWithJSON(t, "DELETE", "/api/v1/admin/users/user2/badges", api.UserBadgeOption{BadgeSlugs: []string{"badge1"}}).AddTokenAuth(token), http.StatusNoContent)
}

func TestAPIDeleteCurrentToken(t *testing.T) {
	defer tests.PrepareTestEnv(t)()

	token := getUserToken(t, "user2", auth_model.AccessTokenScopeReadUser)
	MakeRequest(t, NewRequest(t, "DELETE", "/api/v1/token").AddTokenAuth(token), http.StatusNoContent)
	MakeRequest(t, NewRequest(t, "DELETE", "/api/v1/token").AddTokenAuth(token), http.StatusUnauthorized)
}

func TestAPIOrgHooksMembersDelete(t *testing.T) {
	defer tests.PrepareTestEnv(t)()

	ownerToken := getUserToken(t, "user2", auth_model.AccessTokenScopeWriteOrganization)
	adminToken := getUserToken(t, "user1", auth_model.AccessTokenScopeWriteAdmin, auth_model.AccessTokenScopeWriteOrganization)
	hookOption := api.CreateHookOption{Type: "gitea", Config: api.CreateHookOptionConfig{"url": "http://127.0.0.1:1/", "content_type": "json"}, Events: []string{"issues"}}
	inactive := false
	for _, c := range []struct{ url, token string }{{"/api/v1/orgs/org3/hooks", ownerToken}, {"/api/v1/admin/hooks", adminToken}} {
		resp := MakeRequest(t, NewRequestWithJSON(t, "POST", c.url, hookOption).AddTokenAuth(c.token), http.StatusCreated)
		hookURL := fmt.Sprintf("%s/%d", c.url, DecodeJSON(t, resp, &api.Hook{}).ID)
		MakeRequest(t, NewRequestWithJSON(t, "PATCH", hookURL, api.EditHookOption{Active: &inactive}).AddTokenAuth(c.token), http.StatusOK)
		MakeRequest(t, NewRequest(t, "DELETE", hookURL).AddTokenAuth(c.token), http.StatusNoContent)
	}

	MakeRequest(t, NewRequest(t, "PUT", "/api/v1/teams/2/members/user5").AddTokenAuth(ownerToken), http.StatusNoContent)
	MakeRequest(t, NewRequest(t, "DELETE", "/api/v1/teams/2/members/user5").AddTokenAuth(ownerToken), http.StatusNoContent)
	MakeRequest(t, NewRequest(t, "PUT", "/api/v1/teams/2/members/user5").AddTokenAuth(ownerToken), http.StatusNoContent)
	MakeRequest(t, NewRequest(t, "DELETE", "/api/v1/orgs/org3/members/user5").AddTokenAuth(ownerToken), http.StatusNoContent)

	MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/orgs", api.CreateOrgOption{UserName: "org_to_delete"}).AddTokenAuth(adminToken), http.StatusCreated)
	MakeRequest(t, NewRequest(t, "DELETE", "/api/v1/orgs/org_to_delete").AddTokenAuth(adminToken), http.StatusNoContent)

	MakeRequest(t, NewRequestWithJSON(t, "PATCH", "/api/v1/admin/users/user5", api.EditUserOption{Type: api.UserTypeStringBot}).AddTokenAuth(adminToken), http.StatusOK)
	MakeRequest(t, NewRequestWithJSON(t, "PATCH", "/api/v1/admin/users/user5", api.EditUserOption{Type: api.UserTypeStringUser}).AddTokenAuth(adminToken), http.StatusOK)
}
