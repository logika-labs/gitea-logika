// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package private

import (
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
	s := startCheck(ctx, "git_serv_key", attribute.Int64("ssh_key_id", keyID))
	defer s.end()
	if keyID <= 0 {
		s.refuse("refused_bad_key_id", http.StatusBadRequest, "Bad key id: %d", keyID)
		return
	}
	results := private.KeyAndOwner{}

	key, err := asymkey_model.GetPublicKeyByID(ctx, keyID)
	if err != nil {
		if asymkey_model.IsErrKeyNotExist(err) {
			s.refuse("refused_key_not_found", http.StatusUnauthorized, "Cannot find key: %d", keyID)
			return
		}
		s.internal("Unable to get public key: %d Error: %v", keyID, err)
		return
	}
	results.Key = key

	if key.Type == asymkey_model.KeyTypeUser || key.Type == asymkey_model.KeyTypePrincipal {
		user, err := user_model.GetUserByID(ctx, key.OwnerID)
		if err != nil {
			if user_model.IsErrUserNotExist(err) {
				s.refuse("refused_key_owner_missing", http.StatusUnauthorized, "Cannot find owner with id: %d for key: %d", key.OwnerID, keyID)
				return
			}
			s.internal("Unable to get owner with id: %d for public key: %d Error: %v", key.OwnerID, keyID, err)
			return
		}
		s.set(attribute.Int64("user_id", user.ID), attribute.Bool("user_is_active", user.IsActive), attribute.Bool("user_login_prohibited", user.ProhibitLogin))
		if !user.IsActive || user.ProhibitLogin {
			s.refuse("refused_account_disabled", http.StatusForbidden, "Your account is disabled.")
			return
		}
		results.Owner = user
	}
	ctx.JSON(http.StatusOK, &results)
}

// ServCommand returns information about the provided keyid
func ServCommand(ctx *context.PrivateContext) {
	keyID := ctx.PathParamInt64("keyid")
	reqOwnerName := ctx.PathParam("owner")
	reqRepoName := ctx.PathParam("repo")
	mode := perm.AccessMode(ctx.FormInt("mode"))
	verb := ctx.FormString("verb")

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
	s := startCheck(ctx, "git_serv_command",
		attribute.Int64("ssh_key_id", keyID),
		attribute.Bool("is_wiki", results.IsWiki),
		attribute.String("serv_verb", verb),
		attribute.Int("access_mode_requested_level", int(mode)))
	defer s.end()

	owner, err := user_model.GetUserByName(ctx, results.OwnerName)
	if err != nil {
		if !user_model.IsErrUserNotExist(err) {
			s.internal("Unable to get repository owner for %s, error: %v", repoLogName, err)
			return
		}

		// Check if there is a user redirect for the requested owner
		redirectedUserID, err := user_model.LookupUserRedirect(ctx, results.OwnerName)
		if err != nil {
			s.refuse("refused_repo_not_found", http.StatusNotFound, "Cannot find repository %s", repoLogName)
			return
		}
		redirectUser, err := user_model.GetUserByID(ctx, redirectedUserID)
		if err != nil {
			s.refuse("refused_repo_not_found", http.StatusNotFound, "Cannot find repository: %s", repoLogName)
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
			s.internal("Unable to get repository %s, error: %v", repoLogName, err)
			return
		}

		redirectedRepoID, err := repo_model.LookupRedirect(ctx, owner.ID, results.RepoName)
		if err == nil {
			redirectedRepo, err := repo_model.GetRepositoryByID(ctx, redirectedRepoID)
			if err == nil {
				log.Info("Repository %s has been redirected to %s/%s", repoLogName, redirectedRepo.OwnerName, redirectedRepo.Name)
				repo = redirectedRepo
				if err = repo.LoadOwner(ctx); err != nil {
					s.internal("Unable to repository owner %d", repo.OwnerID)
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
				s.refuse("refused_repo_not_found", http.StatusNotFound, "Cannot find repository %s", repoLogName)
				return
			}
		}
	}

	s.set(attribute.Bool("repo_exists", repo != nil), attribute.Bool("owner_is_active", owner.IsActive), attribute.Bool("owner_is_organization", owner.IsOrganization()))
	if repo != nil {
		s.set(attribute.Int64("repo_id", repo.ID), attribute.Bool("repo_is_private", repo.IsPrivate), attribute.Bool("repo_is_archived", repo.IsArchived), attribute.Bool("repo_is_mirror", repo.IsMirror))
	}
	if !owner.IsOrganization() && !owner.IsActive {
		s.refuse("refused_owner_inactive", http.StatusForbidden, "Repository cannot be accessed, the owner is inactive.")
		return
	}

	if repo != nil {
		repo.Owner = owner
		repo.OwnerName = owner.Name
		results.RepoID = repo.ID

		if repo.IsBeingCreated() {
			s.refuse("refused_repo_being_created", http.StatusForbidden, "Repository is being created, you could retry after it finished")
			return
		}

		if repo.IsBroken() {
			s.refuse("refused_repo_broken", http.StatusForbidden, "Repository is in a broken state")
			return
		}

		// We can shortcut at this point if the repo is a mirror
		if mode > perm.AccessModeRead && repo.IsMirror {
			s.refuse("refused_mirror_readonly", http.StatusForbidden, "Mirror Repository %s is read-only", repoLogName)
			return
		}
	}

	// Get the Public Key represented by the keyID
	key, err := asymkey_model.GetPublicKeyByID(ctx, keyID)
	if err != nil {
		if asymkey_model.IsErrKeyNotExist(err) {
			s.refuse("refused_key_not_found", http.StatusNotFound, "Cannot find key: %d", keyID)
			return
		}
		s.internal("Unable to get key: %d, error: %v", keyID, err)
		return
	}
	results.PublicKeyID = key.ID

	var deployKey *deploykey_model.DeployKey
	var user *user_model.User
	if key.Type == asymkey_model.KeyTypeDeploy {
		if repo == nil {
			s.refuse("refused_repo_not_found", http.StatusNotFound, "Cannot find repository %s", repoLogName)
			return
		}
		deployKey, err = deploykey_model.GetDeployKeyByRepoPublicKey(ctx, repo.ID, key.ID)
		if err != nil {
			if deploykey_model.IsErrDeployKeyNotExist(err) {
				s.refuse("refused_deploy_key_no_access", http.StatusNotFound, "Deploy-key %d:%s has no %q permission for %s.", key.ID, key.Name, modeString, repoLogName)
				return
			}
			s.internal("Unable to get deploy for public (deploy) key %d for %s, error: %v", key.ID, repoLogName, err)
			return
		}
		user = user_model.NewDeployKeyUserWithKeyID(deployKey.ID)
	} else {
		// Get the user represented by the Key
		user, err = user_model.GetUserByID(ctx, key.OwnerID)
		if err != nil {
			if user_model.IsErrUserNotExist(err) {
				s.refuse("refused_key_owner_missing", http.StatusUnauthorized, "Public key %d:%s owner %d does not exist.", key.ID, key.Name, key.OwnerID)
				return
			}
			s.internal("Unable to get key owner %d for public key %d:%s, error: %v", key.OwnerID, key.ID, key.Name, err)
			return
		}
		if !user.IsActive || user.ProhibitLogin {
			s.refuse("refused_account_disabled", http.StatusForbidden, "Your account is disabled.")
			return
		}
	}

	results.UserID = user.ID
	results.UserName = user.Name
	s.set(attribute.Int64("user_id", user.ID), attribute.Bool("user_is_active", user.IsActive), attribute.Bool("user_login_prohibited", user.ProhibitLogin))
	if !user.KeepEmailPrivate {
		results.UserEmail = user.Email
	}
	if user.ExtDoerData != nil {
		results.UserExtDoerData = user.ExtDoerData.EncodeToString()
	}

	// Don't allow pushing if the repo is archived
	if repo != nil && mode > perm.AccessModeRead && repo.IsArchived {
		s.refuse("refused_archived", http.StatusUnauthorized, "Repo %s is archived.", repoLogName)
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

		userPerm, err := access_model.GetDoerRepoPermission(ctx, repo, user)
		if err != nil {
			s.internal("Unable to get permissions for %-v with key %d in %-v, error: %v", user, key.ID, repo, err)
			return
		}

		userMode := userPerm.UnitAccessMode(unitType)
		s.set(attribute.Int("access_mode_required_level", int(mode)), attribute.Int("access_mode_granted_level", int(userMode)))
		if userMode < mode {
			s.refuse("refused_no_permission", http.StatusUnauthorized, "User key %d:%s has no %q permission for %s", key.ID, key.Name, modeString, repoLogName)
			return
		}
	}

	if repo == nil {
		pushCreateEnabled := util.Iif(owner.IsOrganization(), setting.Repository.EnablePushCreateOrg, setting.Repository.EnablePushCreateUser)
		s.set(attribute.Bool("push_create_enabled", pushCreateEnabled))
		if owner.IsOrganization() && !setting.Repository.EnablePushCreateOrg {
			s.refuse("refused_push_create_disabled", http.StatusForbidden, "Push to create is not enabled for organizations.")
			return
		}
		if !owner.IsOrganization() && !setting.Repository.EnablePushCreateUser {
			s.refuse("refused_push_create_disabled", http.StatusForbidden, "Push to create is not enabled for users.")
			return
		}

		repo, err = repo_service.PushCreateRepo(ctx, user, owner, results.RepoName)
		if err != nil {
			s.internal("pushCreateRepo: %v", err)
			return
		}
		results.RepoID = repo.ID
		s.outcome = "allowed_push_create"
		s.set(attribute.Int64("repo_id", repo.ID))
	}

	if results.IsWiki {
		// Ensure the wiki is enabled before we allow access to it
		if _, err := repo.GetUnit(ctx, unit.TypeWiki); err != nil {
			if repo_model.IsErrUnitTypeNotExist(err) {
				s.refuse("refused_wiki_disabled", http.StatusForbidden, "repository wiki is disabled")
				return
			}
			s.internal("Failed to get the wiki unit in %-v, error: %v", repo, err)
			return
		}

		// Finally if we're trying to touch the wiki we should init it
		if err = wiki_service.InitWiki(ctx, repo); err != nil {
			s.internal("Failed to initialize the wiki in %-v, error: %v", repo, err)
			return
		}
	}

	gitRepo := util.Iif(results.IsWiki, repo.WikiStorageRepo(), repo.CodeStorageRepo())
	results.RepoStoragePath = gitrepo.RepoLocalPath(gitRepo)
	log.Debug("Serv Results: %+v", results)
	ctx.JSON(http.StatusOK, results)
	// We will update the keys in a different call.
}
