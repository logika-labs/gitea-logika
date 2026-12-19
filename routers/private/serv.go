// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package private

import (
	"fmt"
	"net/http"
	"strings"

	asymkey_model "gitea.dev/models/asymkey"
	deploykey_model "gitea.dev/models/deploykey"
	"gitea.dev/models/perm"
	access_model "gitea.dev/models/perm/access"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unit"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/git"
	"gitea.dev/modules/git/gitrepo"
	"gitea.dev/modules/log"
	"gitea.dev/modules/private"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/util"
	"gitea.dev/services/context"
	repo_service "gitea.dev/services/repository"
	wiki_service "gitea.dev/services/wiki"

	"go.opentelemetry.io/otel/attribute"
)

// ServNoCommand returns information about the provided keyid
func ServNoCommand(ctx *context.PrivateContext) {
	keyID := ctx.PathParamInt64("keyid")
	op := startPrivateOp(ctx, "serv_key_info", attribute.Int64("ssh_key_id", keyID))
	defer op.end()
	if keyID <= 0 {
		op.refusePrivatef("refused_bad_key_id", http.StatusBadRequest, "Bad key id: %d", keyID)
		return
	}
	results := private.KeyAndOwner{}

	key, err := asymkey_model.GetPublicKeyByID(ctx, keyID)
	if err != nil {
		if asymkey_model.IsErrKeyNotExist(err) {
			op.refusePrivatef("refused_key_not_found", http.StatusUnauthorized, "Cannot find key: %d", keyID)
			return
		}
		op.failPrivatef("Unable to get public key: %d Error: %v", keyID, err)
		return
	}
	results.Key = key
	op.setPrivateAttrs(attribute.String("ssh_key_kind", sshKeyTypeName(key.Type)), attribute.Int64("ssh_key_owner_id", key.OwnerID))

	if key.Type == asymkey_model.KeyTypeUser || key.Type == asymkey_model.KeyTypePrincipal {
		user, err := user_model.GetUserByID(ctx, key.OwnerID)
		if err != nil {
			if user_model.IsErrUserNotExist(err) {
				op.refusePrivatef("refused_owner_not_found", http.StatusUnauthorized, "Cannot find owner with id: %d for key: %d", key.OwnerID, keyID)
				return
			}
			op.failPrivatef("Unable to get owner with id: %d for public key: %d Error: %v", key.OwnerID, keyID, err)
			return
		}
		op.setPrivateAttrs(attribute.Int64("actor_id", user.ID), attribute.Bool("actor_is_active", user.IsActive), attribute.Bool("actor_prohibit_login", user.ProhibitLogin))
		if !user.IsActive || user.ProhibitLogin {
			op.refusePrivatef("refused_account_disabled", http.StatusForbidden, "Your account is disabled.")
			return
		}
		results.Owner = user
	}
	op.setPrivateOutcome("found")
	ctx.JSON(http.StatusOK, &results)
}

func sshKeyTypeName(t asymkey_model.KeyType) string {
	switch t {
	case asymkey_model.KeyTypeUser:
		return "user"
	case asymkey_model.KeyTypeDeploy:
		return "deploy"
	case asymkey_model.KeyTypePrincipal:
		return "principal"
	}
	return fmt.Sprintf("unknown_%d", t)
}

// ServCommand returns information about the provided keyid
func ServCommand(ctx *context.PrivateContext) {
	keyID := ctx.PathParamInt64("keyid")
	reqOwnerName := ctx.PathParam("owner")
	reqRepoName := ctx.PathParam("repo")
	mode := perm.AccessMode(ctx.FormInt("mode"))
	verb := ctx.FormString("verb")
	op := startPrivateOp(ctx, "serv_command",
		attribute.Int64("ssh_key_id", keyID),
		attribute.Int("serv_mode_requested", int(mode)),
		attribute.String("serv_verb", verb),
		attribute.Bool("require_signin_strict", setting.Service.RequireSignInViewStrict),
	)
	defer op.end()

	// Set the basic parts of the results to return
	results := private.ServCommandResults{
		OwnerName:   reqOwnerName, // it might be changed if there is "renamed user redirection"
		RepoName:    reqRepoName,  // it might be changed if there is "renamed repo redirection", or the repo is a wiki
		PublicKeyID: keyID,
	}
	repoLogName := reqOwnerName + "/" + reqRepoName

	if reqWikiRepoName, ok := strings.CutSuffix(reqRepoName, ".wiki"); ok {
		// in which case we need to look at the wiki, trim the ".wiki" suffix, only use the main repo name
		results.IsWiki = true
		results.RepoName = reqWikiRepoName
	}
	unitType := util.Iif(results.IsWiki, unit.TypeWiki, unit.TypeCode)
	modeString := mode.ToString()
	op.setPrivateAttrs(attribute.Bool("is_wiki", results.IsWiki))

	owner, err := user_model.GetUserByName(ctx, results.OwnerName)
	if err != nil {
		if !user_model.IsErrUserNotExist(err) {
			op.failPrivatef("Unable to get repository owner for %s, error: %v", repoLogName, err)
			return
		}

		// Check if there is a user redirect for the requested owner
		redirectedUserID, err := user_model.LookupUserRedirect(ctx, results.OwnerName)
		if err != nil {
			op.setPrivateAttrs(attribute.Bool("serv_owner_redirected", false))
			op.refusePrivatef("refused_repo_not_found", http.StatusNotFound, "Cannot find repository %s", repoLogName)
			return
		}
		op.setPrivateAttrs(attribute.Bool("serv_owner_redirected", true))
		redirectUser, err := user_model.GetUserByID(ctx, redirectedUserID)
		if err != nil {
			op.refusePrivatef("refused_repo_not_found", http.StatusNotFound, "Cannot find repository: %s", repoLogName)
			return
		}

		log.Debug("User %s has been redirected to %s", results.OwnerName, redirectUser.Name)
		results.OwnerName = redirectUser.Name
		owner = redirectUser
	}

	// Now get the Repository and set the results section
	repo, err := repo_model.GetRepositoryByName(ctx, owner.ID, results.RepoName)
	if err != nil {
		if !repo_model.IsErrRepoNotExist(err) {
			op.failPrivatef("Unable to get repository %s, error: %v", repoLogName, err)
			return
		}

		redirectedRepoID, err := repo_model.LookupRedirect(ctx, owner.ID, results.RepoName)
		if err == nil {
			redirectedRepo, err := repo_model.GetRepositoryByID(ctx, redirectedRepoID)
			if err == nil {
				log.Info("Repository %s has been redirected to %s/%s", repoLogName, redirectedRepo.OwnerName, redirectedRepo.Name)
				op.setPrivateAttrs(attribute.Bool("serv_repo_redirected", true))
				repo = redirectedRepo
				if err = repo.LoadOwner(ctx); err != nil {
					op.failPrivatef("Unable to repository owner %d", repo.OwnerID)
					return
				}
				owner = repo.Owner
				results.RepoName = redirectedRepo.Name
				results.OwnerName = redirectedRepo.OwnerName
				repoLogName = results.OwnerName + "/" + results.RepoName + util.Iif(results.IsWiki, ".wiki", "")
			} else {
				log.Warn("Repo %s has a redirect to repo with ID %d, but no repo with this ID could be found. Trying without redirect...", repoLogName, redirectedRepoID)
			}
		}

		if repo == nil {
			if mode == perm.AccessModeRead {
				// User is fetching/cloning a non-existent repository
				op.refusePrivatef("refused_repo_not_found", http.StatusNotFound, "Cannot find repository %s", repoLogName)
				return
			}
		}
	}

	op.setPrivateAttrs(
		attribute.Int64("owner_id", owner.ID),
		attribute.Bool("owner_is_org", owner.IsOrganization()),
		attribute.Bool("owner_is_active", owner.IsActive),
		attribute.String("owner_visibility", owner.Visibility.String()),
	)
	if !owner.IsOrganization() && !owner.IsActive {
		op.refusePrivatef("refused_owner_inactive", http.StatusForbidden, "Repository cannot be accessed, the owner is inactive.")
		return
	}

	if repo != nil {
		repo.Owner = owner
		repo.OwnerName = owner.Name
		results.RepoID = repo.ID
		op.setPrivateAttrs(
			attribute.Int64("repo_id", repo.ID),
			attribute.Bool("repo_is_private", repo.IsPrivate),
			attribute.Bool("repo_is_mirror", repo.IsMirror),
			attribute.Bool("repo_is_archived", repo.IsArchived),
		)

		if repo.IsBeingCreated() {
			op.refusePrivatef("refused_repo_being_created", http.StatusForbidden, "Repository is being created, you could retry after it finished")
			return
		}

		if repo.IsBroken() {
			op.refusePrivatef("refused_repo_broken", http.StatusForbidden, "Repository is in a broken state")
			return
		}

		// We can shortcut at this point if the repo is a mirror
		if mode > perm.AccessModeRead && repo.IsMirror {
			op.refusePrivatef("refused_mirror_read_only", http.StatusForbidden, "Mirror Repository %s is read-only", repoLogName)
			return
		}
	} else {
		op.setPrivateAttrs(attribute.Int64("repo_id", 0))
	}

	// Get the Public Key represented by the keyID
	key, err := asymkey_model.GetPublicKeyByID(ctx, keyID)
	if err != nil {
		if asymkey_model.IsErrKeyNotExist(err) {
			op.refusePrivatef("refused_key_not_found", http.StatusNotFound, "Cannot find key: %d", keyID)
			return
		}
		op.failPrivatef("Unable to get key: %d, error: %v", keyID, err)
		return
	}
	results.PublicKeyID = key.ID
	op.setPrivateAttrs(attribute.String("ssh_key_kind", sshKeyTypeName(key.Type)), attribute.Int64("ssh_key_owner_id", key.OwnerID))

	var deployKey *deploykey_model.DeployKey
	var user *user_model.User
	if key.Type == asymkey_model.KeyTypeDeploy {
		if repo == nil {
			op.refusePrivatef("refused_repo_not_found", http.StatusNotFound, "Cannot find repository %s", repoLogName)
			return
		}
		deployKey, err = deploykey_model.GetDeployKeyByRepoPublicKey(ctx, repo.ID, key.ID)
		if err != nil {
			if deploykey_model.IsErrDeployKeyNotExist(err) {
				op.refusePrivatef("refused_deploy_key_not_on_repo", http.StatusNotFound, "Deploy-key %d:%s has no %q permission for %s.", key.ID, key.Name, modeString, repoLogName)
				return
			}
			op.failPrivatef("Unable to get deploy for public (deploy) key %d for %s, error: %v", key.ID, repoLogName, err)
			return
		}
		op.setPrivateAttrs(attribute.Int64("deploy_key_repo_id", deployKey.RepoID), attribute.Int("deploy_key_mode", int(deployKey.Mode)))
		user = user_model.NewDeployKeyUserWithKeyID(deployKey.ID)
	} else {
		// Get the user represented by the Key
		user, err = user_model.GetUserByID(ctx, key.OwnerID)
		if err != nil {
			if user_model.IsErrUserNotExist(err) {
				op.refusePrivatef("refused_key_owner_not_found", http.StatusUnauthorized, "Public key %d:%s owner %d does not exist.", key.ID, key.Name, key.OwnerID)
				return
			}
			op.failPrivatef("Unable to get key owner %d for public key %d:%s, error: %v", key.OwnerID, key.ID, key.Name, err)
			return
		}
		op.setPrivateAttrs(attribute.Bool("actor_is_active", user.IsActive), attribute.Bool("actor_prohibit_login", user.ProhibitLogin))
		if !user.IsActive || user.ProhibitLogin {
			op.refusePrivatef("refused_account_disabled", http.StatusForbidden, "Your account is disabled.")
			return
		}
	}
	op.setPrivateAttrs(attribute.Int64("actor_id", user.ID), attribute.Bool("actor_is_admin", user.IsAdmin), attribute.Bool("actor_is_restricted", user.IsRestricted))

	results.UserID = user.ID
	results.UserName = user.Name
	if !user.KeepEmailPrivate {
		results.UserEmail = user.Email
	}
	if user.ExtDoerData != nil {
		results.UserExtDoerData = user.ExtDoerData.EncodeToString()
	}

	// Don't allow pushing if the repo is archived
	if repo != nil && mode > perm.AccessModeRead && repo.IsArchived {
		op.refusePrivatef("refused_archived", http.StatusUnauthorized, "Repo %s is archived.", repoLogName)
		return
	}

	// Permissions checking:
	if repo != nil &&
		(mode > perm.AccessModeRead ||
			repo.IsPrivate ||
			owner.Visibility.IsPrivate() ||
			user.IsRestricted ||
			setting.Service.RequireSignInViewStrict) {
		// Because of the special ref "refs/for" (AGit) we will need to delay write permission check,
		// AGit flow needs to write its own ref when the doer has "reader" permission (allowing to create PR).
		// The real permission check is done in HookPreReceive (routers/private/hook_pre_receive.go).
		// Here it should relax the permission check for "git push (git-receive-pack)", but not for others like LFS operations.
		if git.DefaultFeatures().SupportProcReceive && unitType == unit.TypeCode && verb == git.CmdVerbReceivePack {
			mode = perm.AccessModeRead
		}
		op.setPrivateAttrs(attribute.Int("serv_mode_checked", int(mode)))

		userPerm, err := access_model.GetDoerRepoPermission(ctx, repo, user)
		if err != nil {
			op.failPrivatef("Unable to get permissions for %-v with key %d in %-v, error: %v", user, key.ID, repo, err)
			return
		}

		userMode := userPerm.UnitAccessMode(unitType)
		op.setPrivateAttrs(attribute.Int("actor_unit_access", int(userMode)))
		if userMode < mode {
			op.refusePrivatef("refused_no_permission", http.StatusUnauthorized, "User key %d:%s has no %q permission for %s", key.ID, key.Name, modeString, repoLogName)
			return
		}
	}

	outcome := "granted"
	if repo == nil {
		op.setPrivateAttrs(attribute.Bool("push_create_org_enabled", setting.Repository.EnablePushCreateOrg), attribute.Bool("push_create_user_enabled", setting.Repository.EnablePushCreateUser))
		if owner.IsOrganization() && !setting.Repository.EnablePushCreateOrg {
			op.refusePrivatef("refused_push_create_disabled", http.StatusForbidden, "Push to create is not enabled for organizations.")
			return
		}
		if !owner.IsOrganization() && !setting.Repository.EnablePushCreateUser {
			op.refusePrivatef("refused_push_create_disabled", http.StatusForbidden, "Push to create is not enabled for users.")
			return
		}

		repo, err = repo_service.PushCreateRepo(ctx, user, owner, results.RepoName)
		if err != nil {
			op.failPrivatef("pushCreateRepo: %v", err)
			return
		}
		results.RepoID = repo.ID
		outcome = "granted_push_create"
		op.setPrivateAttrs(attribute.Int64("created_repo_id", repo.ID))
	}

	if results.IsWiki {
		// Ensure the wiki is enabled before we allow access to it
		if _, err := repo.GetUnit(ctx, unit.TypeWiki); err != nil {
			if repo_model.IsErrUnitTypeNotExist(err) {
				op.refusePrivatef("refused_wiki_disabled", http.StatusForbidden, "repository wiki is disabled")
				return
			}
			op.failPrivatef("Failed to get the wiki unit in %-v, error: %v", repo, err)
			return
		}

		// Finally if we're trying to touch the wiki we should init it
		if err = wiki_service.InitWiki(ctx, repo); err != nil {
			op.failPrivatef("Failed to initialize the wiki in %-v, error: %v", repo, err)
			return
		}
	}

	gitRepo := util.Iif(results.IsWiki, repo.WikiStorageRepo(), repo.CodeStorageRepo())
	results.RepoStoragePath = gitrepo.RepoLocalPath(gitRepo)
	log.Debug("Serv Results: %+v", results)
	op.setPrivateOutcome(outcome)
	ctx.JSON(http.StatusOK, results)
	// We will update the keys in a different call.
}
