// Copyright 2014 The Gogs Authors. All rights reserved.
// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	auth_model "gitea.dev/models/auth"
	"gitea.dev/models/db"
	"gitea.dev/models/perm"
	access_model "gitea.dev/models/perm/access"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unit"
	"gitea.dev/modules/git"
	"gitea.dev/modules/git/gitcmd"
	"gitea.dev/modules/git/gitrepo"
	"gitea.dev/modules/httplib"
	"gitea.dev/modules/log"
	repo_module "gitea.dev/modules/repository"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/structs"
	"gitea.dev/modules/util"
	"gitea.dev/routers/web/repo/repotrace"
	"gitea.dev/services/context"
	repo_service "gitea.dev/services/repository"

	"github.com/go-chi/cors"
	"go.opentelemetry.io/otel/attribute"
)

func HTTPGitEnabledHandler(ctx *context.Context) {
	if setting.Repository.DisableHTTPGit {
		span := repotrace.StartRepoHandler(ctx, "git_http_request", attribute.Bool("http_git_disabled", true))
		span.Refuse("http_git_disabled")
		defer span.End()
		ctx.Resp.WriteHeader(http.StatusForbidden)
		_, _ = ctx.Resp.Write([]byte("Interacting with repositories by HTTP protocol is not allowed"))
	}
}

func CorsHandler() func(next http.Handler) http.Handler {
	if setting.Repository.AccessControlAllowOrigin != "" {
		return cors.Handler(cors.Options{
			AllowedOrigins: []string{setting.Repository.AccessControlAllowOrigin},
			AllowedHeaders: []string{"Content-Type", "Authorization", "User-Agent"},
		})
	}
	return func(next http.Handler) http.Handler {
		return next
	}
}

func startGitHTTP(ctx *context.Context, gitService string) *repotrace.Handler {
	return repotrace.StartRepoHandler(ctx, "git_http_request",
		attribute.String("git_service", gitService),
		attribute.Bool("http_git_disabled", setting.Repository.DisableHTTPGit),
	)
}

// httpBase does the common work for git http services,
// including early response, authentication, repository lookup and permission check.
func httpBase(ctx *context.Context, span *repotrace.Handler, optGitService ...string) *serviceHandler {
	if ctx.FormString("go-get") == "1" {
		span.Outcome("go_get_meta")
		context.EarlyResponseForGoGetMeta(ctx)
		return nil
	}

	var serviceType string
	var isPull, receivePack bool
	switch util.OptionalArg(optGitService) {
	case "git-receive-pack":
		serviceType = ServiceTypeReceivePack
		receivePack = true
	case "git-upload-pack":
		serviceType = ServiceTypeUploadPack
		isPull = true
	case "git-upload-archive":
		serviceType = ServiceTypeUploadArchive
		isPull = true
	case "":
		isPull = ctx.Req.Method == http.MethodHead || ctx.Req.Method == http.MethodGet
	default: // unknown service
		span.Refuse("unknown_service")
		ctx.Resp.WriteHeader(http.StatusBadRequest)
		return nil
	}

	var accessMode perm.AccessMode
	if isPull {
		accessMode = perm.AccessModeRead
	} else {
		accessMode = perm.AccessModeWrite
	}

	isWiki := false
	unitType := unit.TypeCode
	repoName := strings.TrimSuffix(ctx.PathParam("reponame"), ".git")
	if strings.HasSuffix(repoName, ".wiki") {
		isWiki = true
		unitType = unit.TypeWiki
		repoName = repoName[:len(repoName)-5]
	}

	owner := ctx.ContextUser
	span.Span.SetAttributes(
		attribute.Int64("access_mode_required", int64(accessMode)),
		attribute.Bool("is_wiki", isWiki),
		attribute.Int64("owner_id", owner.ID),
		attribute.Bool("owner_is_org", owner.IsOrganization()),
		attribute.Bool("owner_is_active", owner.IsActive),
		attribute.Bool("owner_is_public", owner.Visibility == structs.VisibleTypePublic),
		attribute.Bool("require_signin_strict", setting.Service.RequireSignInViewStrict),
	)
	if ctx.Doer != nil {
		span.Span.SetAttributes(
			attribute.Bool("actor_is_active", ctx.Doer.IsActive),
			attribute.Bool("actor_prohibit_login", ctx.Doer.ProhibitLogin),
			attribute.Bool("actor_is_admin", ctx.Doer.IsAdmin),
		)
	}
	if scope, ok := ctx.Data["ApiTokenScope"].(auth_model.AccessTokenScope); ok {
		span.Span.SetAttributes(attribute.String("token_scope", string(scope)))
	}
	if !owner.IsOrganization() && !owner.IsActive {
		span.Refuse("owner_inactive")
		ctx.PlainText(http.StatusForbidden, "Repository cannot be accessed. You cannot push or open issues/pull-requests.")
		return nil
	}

	repoExist := true
	repo, err := repo_model.GetRepositoryByName(ctx, owner.ID, repoName)
	if err != nil {
		if !repo_model.IsErrRepoNotExist(err) {
			span.Fail(err)
			ctx.ServerError("GetRepositoryByName", err)
			return nil
		}

		if redirectRepoID, err := repo_model.LookupRedirect(ctx, owner.ID, repoName); err == nil {
			span.Outcome("redirected", attribute.Int64("redirect_repo_id", redirectRepoID))
			context.RedirectToRepo(ctx.Base, redirectRepoID)
			return nil
		}
		repoExist = false
	}
	span.Span.SetAttributes(attribute.Bool("repo_exists", repoExist))
	if repoExist {
		span.Span.SetAttributes(
			attribute.Int64("repo_id", repo.ID),
			attribute.Bool("repo_is_private", repo.IsPrivate),
			attribute.Bool("repo_is_archived", repo.IsArchived),
			attribute.Bool("repo_is_mirror", repo.IsMirror),
		)
	}

	// Don't allow pushing if the repo is archived
	if repoExist && repo.IsArchived && !isPull {
		span.Refuse("archived")
		ctx.PlainText(http.StatusForbidden, "This repo is archived. You can view files and clone it, but cannot push or open issues/pull-requests.")
		return nil
	}

	// Only public pulls don't need auth: repo must exist, not require-sign-in
	canAnonymousPull := false
	if isPull && repoExist && !setting.Service.RequireSignInViewStrict {
		// allow anonymous pulls if owner is public and repo is public (not private)
		if owner.Visibility == structs.VisibleTypePublic && !repo.IsPrivate {
			canAnonymousPull = true
		}
		// then check "public anonymous access" permission
		if !canAnonymousPull && ctx.Doer == nil {
			anonPerm, err := access_model.GetDoerRepoPermission(ctx, repo, nil)
			if err != nil {
				span.Fail(err)
				ctx.ServerError("GetDoerRepoPermission", err)
				return nil
			}
			span.Span.SetAttributes(attribute.Int64("unit_access_mode", int64(anonPerm.UnitAccessMode(unitType))))
			canAnonymousPull = anonPerm.CanAccess(accessMode, unitType)
		}
	}

	// check access
	if !canAnonymousPull { // not public pull, then either the pull needs auth, or the push needs "write" permission, so ask auth
		if !ctx.IsSigned {
			// TODO: support digit auth - which would be Authorization header with digit
			if setting.OAuth2.Enabled {
				// `Basic realm="Gitea"` tells the GCM to use builtin OAuth2 application: https://github.com/git-ecosystem/git-credential-manager/pull/1442
				ctx.Resp.Header().Set("WWW-Authenticate", `Basic realm="Gitea"`)
			} else {
				// If OAuth2 is disabled, then use another realm to avoid GCM OAuth2 attempt
				ctx.Resp.Header().Set("WWW-Authenticate", `Basic realm="Gitea (Basic Auth)"`)
			}
			span.Refuse("unauthenticated")
			ctx.HTTPError(http.StatusUnauthorized)
			return nil
		}

		context.CheckRepoScopedToken(ctx, repo, auth_model.GetScopeLevelFromAccessMode(accessMode))
		if ctx.Written() {
			span.Refuse("token_scope")
			return nil
		}

		if ctx.IsBasicAuth && ctx.Data["ApiTokenScope"] == nil && ctx.Doer.IsIndividual() {
			_, err = auth_model.GetTwoFactorByUID(ctx, ctx.Doer.ID)
			span.Span.SetAttributes(attribute.Bool("basic_auth_password", true), attribute.Bool("actor_has_two_factor", err == nil))
			if err == nil {
				span.Refuse("two_factor_password")
				// TODO: This response should be changed to "invalid credentials" for security reasons once the expectation behind it (creating an app token to authenticate) is properly documented
				ctx.PlainText(http.StatusUnauthorized, "Users with two-factor authentication enabled cannot perform HTTP/HTTPS operations via plain username and password. Please create and use a personal access token on the user settings page")
				return nil
			} else if !auth_model.IsErrTwoFactorNotEnrolled(err) {
				span.Fail(err)
				ctx.ServerError("IsErrTwoFactorNotEnrolled", err)
				return nil
			}
		}

		if !ctx.Doer.IsActive || ctx.Doer.ProhibitLogin {
			span.Refuse("account_disabled")
			ctx.PlainText(http.StatusForbidden, "Your account is disabled.")
			return nil
		}

		if repoExist {
			// Only the main code repo accepts refs/for pushes, so wiki pushes must keep write checks.
			span.Span.SetAttributes(attribute.Bool("proc_receive", git.DefaultFeatures().SupportProcReceive))
			if git.DefaultFeatures().SupportProcReceive && !isWiki {
				accessMode = perm.AccessModeRead
			}

			p, err := access_model.GetDoerRepoPermission(ctx, repo, ctx.Doer)
			if err != nil {
				span.Fail(err)
				ctx.ServerError("GetDoerRepoPermission", err)
				return nil
			}
			span.Span.SetAttributes(attribute.Int64("unit_access_mode", int64(p.UnitAccessMode(unitType))))

			if !p.CanAccess(accessMode, unitType) {
				span.Refuse("no_permission")
				ctx.PlainText(http.StatusNotFound, "Repository not found")
				return nil
			}

			if !isPull && repo.IsMirror {
				span.Refuse("mirror")
				ctx.PlainText(http.StatusForbidden, "mirror repository is read-only")
				return nil
			}
		}
	}

	if repoExist && repo.IsBeingCreated() {
		span.Refuse("being_created")
		ctx.PlainText(http.StatusForbidden, "Repository is still being created, please retry later")
		return nil
	}

	if !repoExist {
		if !receivePack {
			span.Refuse("repo_not_found")
			ctx.PlainText(http.StatusNotFound, "Repository not found")
			return nil
		}

		if isWiki { // you cannot send wiki operation before create the repository
			span.Refuse("repo_not_found")
			ctx.PlainText(http.StatusNotFound, "Repository not found")
			return nil
		}

		span.Span.SetAttributes(attribute.Bool("push_create_enabled", util.Iif(owner.IsOrganization(), setting.Repository.EnablePushCreateOrg, setting.Repository.EnablePushCreateUser)))
		if owner.IsOrganization() && !setting.Repository.EnablePushCreateOrg {
			span.Refuse("push_create_disabled")
			ctx.PlainText(http.StatusForbidden, "Push to create is not enabled for organizations.")
			return nil
		}
		if !owner.IsOrganization() && !setting.Repository.EnablePushCreateUser {
			span.Refuse("push_create_disabled")
			ctx.PlainText(http.StatusForbidden, "Push to create is not enabled for users.")
			return nil
		}

		// Return dummy payload if GET receive-pack
		if ctx.Req.Method == http.MethodGet {
			span.Outcome("push_create_advertised")
			dummyInfoRefs(ctx)
			return nil
		}

		repo, err = repo_service.PushCreateRepo(ctx, ctx.Doer, owner, repoName)
		if err != nil {
			log.Debug("PushCreateRepo: %v", err)
			if isPushCreateRefusal(err) {
				span.Refuse("push_create")
			} else {
				span.Fail(err)
			}
			ctx.Status(http.StatusNotFound) // TODO: need to refactor PushCreateRepo and its returned errors
			return nil
		}
		span.Span.SetAttributes(attribute.Int64("repo_id", repo.ID), attribute.Bool("push_created", true))
	}

	if isWiki {
		// Ensure the wiki is enabled before we allow access to it
		if _, err := repo.GetUnit(ctx, unit.TypeWiki); err != nil {
			if repo_model.IsErrUnitTypeNotExist(err) {
				span.Refuse("wiki_disabled")
				ctx.PlainText(http.StatusForbidden, "repository wiki is disabled")
				return nil
			}
			span.Fail(err)
			ctx.ServerError("GetUnit(UnitTypeWiki) for "+repo.FullName(), err)
			return nil
		}
	}

	var environ []string
	if !isPull {
		environ = repo_module.DoerPushingEnvironment(ctx.Doer, repo, isWiki)
	}

	span.Outcome("granted")
	return &serviceHandler{serviceType, repo, isWiki, environ}
}

// isPushCreateRefusal tells the push-to-create errors that refuse the pusher's own request from failures
func isPushCreateRefusal(err error) bool {
	return repo_model.IsErrRepoAlreadyExist(err) || repo_model.IsErrReachLimitOfRepo(err) ||
		db.IsErrNameReserved(err) || db.IsErrNamePatternNotAllowed(err) || db.IsErrNameCharsNotAllowed(err) ||
		strings.HasPrefix(err.Error(), "cannot push-create repository")
}

var (
	infoRefsCache []byte
	infoRefsOnce  sync.Once
)

func dummyInfoRefs(ctx *context.Context) {
	infoRefsOnce.Do(func() {
		tmpEmptyRepoDir, cleanup, err := setting.AppDataTempDir("git-repo-content").MkdirTempRandom("gitea-info-refs-cache")
		if err != nil {
			log.Error("Failed to create temp dir for git-receive-pack cache: %v", err)
			return
		}
		defer cleanup()

		if err := git.InitRepositoryLocal(ctx, tmpEmptyRepoDir, true, git.Sha1ObjectFormat.Name()); err != nil {
			log.Error("Failed to init bare repo for git-receive-pack cache: %v", err)
			return
		}

		refs, _, err := gitcmd.NewCommand("receive-pack", "--stateless-rpc", "--advertise-refs", ".").
			WithDir(tmpEmptyRepoDir).
			RunStdBytes(ctx)
		if err != nil {
			log.Error("Failed to prepare git-receive-pack cache: %v", err)
		}

		log.Debug("populating infoRefsCache: \n%s", string(refs))
		infoRefsCache = refs
	})

	ctx.RespHeader().Set("Expires", "Fri, 01 Jan 1980 00:00:00 GMT")
	ctx.RespHeader().Set("Pragma", "no-cache")
	ctx.RespHeader().Set("Cache-Control", "no-cache, max-age=0, must-revalidate")
	ctx.RespHeader().Set("Content-Type", "application/x-git-receive-pack-advertisement")
	_ = pktLineWriteText(ctx.Resp, "# service=git-receive-pack")
	_ = pktLineWriteFlush(ctx.Resp)
	_, _ = ctx.Resp.Write(infoRefsCache)
}

type serviceHandler struct {
	serviceType string

	repo    *repo_model.Repository
	isWiki  bool
	environ []string
}

func (h *serviceHandler) getStorageRepo() git.RepositoryFacade {
	if h.isWiki {
		return h.repo.WikiStorageRepo()
	}
	return h.repo.CodeStorageRepo()
}

func setHeaderNoCache(ctx *context.Context) {
	ctx.Resp.Header().Set("Expires", "Fri, 01 Jan 1980 00:00:00 GMT")
	ctx.Resp.Header().Set("Pragma", "no-cache")
	ctx.Resp.Header().Set("Cache-Control", "no-cache, max-age=0, must-revalidate")
}

func setHeaderCacheForever(ctx *context.Context) {
	now := time.Now().Unix()
	expires := now + 365*86400 // 365 days
	ctx.Resp.Header().Set("Date", strconv.FormatInt(now, 10))
	ctx.Resp.Header().Set("Expires", strconv.FormatInt(expires, 10))
	ctx.Resp.Header().Set("Cache-Control", "public, max-age=31536000")
}

func (h *serviceHandler) sendFile(ctx *context.Context, contentType, file string) {
	fs := gitrepo.RepoLocalFS(h.getStorageRepo())
	ctx.Resp.Header().Set("Content-Type", contentType)
	relPath := util.PathJoinRelX(file)
	http.ServeFileFS(ctx.Resp, ctx.Req, fs, relPath)
}

// one or more key=value pairs separated by colons
var safeGitProtocolHeader = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^[0-9a-zA-Z]+=[0-9a-zA-Z]+(:[0-9a-zA-Z]+=[0-9a-zA-Z]+)*$`)
})

func prepareGitCmdEnvs(ctx *context.Context, h *serviceHandler, more ...string) []string {
	envs := slices.Clone(os.Environ())
	envs = append(envs, h.environ...)
	envs = append(envs, more...)
	if protocol := ctx.Req.Header.Get("Git-Protocol"); protocol != "" && safeGitProtocolHeader().MatchString(protocol) {
		envs = append(envs, "GIT_PROTOCOL="+protocol)
	}
	return envs
}

func prepareGitCmdWithAllowedService(service string, allowedServices []string) *gitcmd.Command {
	if !slices.Contains(allowedServices, service) {
		return nil
	}
	switch service {
	case ServiceTypeReceivePack:
		return gitcmd.NewCommand(ServiceTypeReceivePack)
	case ServiceTypeUploadPack:
		return gitcmd.NewCommand(ServiceTypeUploadPack)
	case ServiceTypeUploadArchive:
		return gitcmd.NewCommand(ServiceTypeUploadArchive)
	default:
		return nil
	}
}

func serviceRPC(ctx *context.Context, service string) {
	defer ctx.Req.Body.Close()
	span := startGitHTTP(ctx, "git-"+service)
	defer span.End()
	h := httpBase(ctx, span, "git-"+service)
	if h == nil {
		return
	}

	expectedContentType := fmt.Sprintf("application/x-git-%s-request", service)
	if ctx.Req.Header.Get("Content-Type") != expectedContentType {
		log.Debug("Content-Type (%q) doesn't match expected: %q", ctx.Req.Header.Get("Content-Type"), expectedContentType)
		span.Refuse("bad_content_type")
		ctx.Resp.WriteHeader(http.StatusBadRequest)
		return
	}

	cmd := prepareGitCmdWithAllowedService(service, []string{ServiceTypeUploadPack, ServiceTypeReceivePack, ServiceTypeUploadArchive})
	if cmd == nil {
		span.Refuse("unknown_service")
		ctx.Resp.WriteHeader(http.StatusBadRequest)
		return
	}
	// git upload-archive does not have a "--stateless-rpc" option
	if service == ServiceTypeUploadPack || service == ServiceTypeReceivePack {
		cmd.AddArguments("--stateless-rpc")
	}

	ctx.Resp.Header().Set("Content-Type", fmt.Sprintf("application/x-git-%s-result", service))

	reqBody := ctx.Req.Body

	// Handle GZIP.
	if ctx.Req.Header.Get("Content-Encoding") == "gzip" {
		var err error
		reqBody, err = gzip.NewReader(reqBody)
		if err != nil {
			span.Refuse("bad_gzip_body")
			ctx.Resp.WriteHeader(http.StatusBadRequest)
			return
		}
	}

	// set SSH_ORIGINAL_COMMAND to allow pre-receive and post-receive hooks
	gitCmdEnvs := prepareGitCmdEnvs(ctx, h, "SSH_ORIGINAL_COMMAND="+service)
	err := cmd.AddArguments(".").
		WithRepo(h.getStorageRepo()).WithEnv(gitCmdEnvs).
		WithStdinCopy(reqBody).
		WithStdoutCopy(ctx.Resp).
		RunWithStderr(ctx)
	if err != nil && !gitcmd.IsErrorCanceledOrKilled(err) && !httplib.IsClientOrNetworkError(ctx, err) {
		span.Fail(err)
		log.Error("Fail to serve RPC(%s) for repo %s: %v", service, h.getStorageRepo().LogString(), err)
	}
}

const (
	ServiceTypeUploadPack    = "upload-pack"
	ServiceTypeReceivePack   = "receive-pack"
	ServiceTypeUploadArchive = "upload-archive"
)

// ServiceUploadPack implements Git Smart HTTP protocol
func ServiceUploadPack(ctx *context.Context) {
	serviceRPC(ctx, ServiceTypeUploadPack)
}

// ServiceReceivePack implements Git Smart HTTP protocol
func ServiceReceivePack(ctx *context.Context) {
	serviceRPC(ctx, ServiceTypeReceivePack)
}

func ServiceUploadArchive(ctx *context.Context) {
	serviceRPC(ctx, ServiceTypeUploadArchive)
}

func pktLineWriteText(w io.Writer, str string) error {
	// https://git-scm.com/docs/gitprotocol-common
	prefix := strconv.FormatInt(int64(len(str)+4+1), 16)
	if len(prefix)%4 != 0 {
		prefix = "0000" + prefix
		prefix = prefix[len(prefix)-4:]
	}
	if _, err := io.WriteString(w, prefix); err != nil {
		return err
	}
	if _, err := io.WriteString(w, str); err != nil {
		return err
	}
	_, err := io.WriteString(w, "\n")
	return err
}

func pktLineWriteFlush(w io.Writer) error {
	_, err := io.WriteString(w, "0000")
	return err
}

// GetInfoRefs implements Git dumb HTTP
// ref: https://git-scm.com/docs/gitprotocol-http , https://git-scm.com/docs/gitprotocol-v2
func GetInfoRefs(ctx *context.Context) {
	span := startGitHTTP(ctx, ctx.FormString("service"))
	defer span.End()
	h := httpBase(ctx, span, ctx.FormString("service")) // git http protocol: "?service=git-<service>"
	if h == nil {
		return
	}

	repo := h.getStorageRepo()
	setHeaderNoCache(ctx)

	if h.serviceType == "" {
		// it's said that some legacy git clients will send requests to "/info/refs" without "service" parameter,
		// although there should be no such case client in the modern days. TODO: not quite sure why we need this UpdateServerInfo logic
		if err := git.UpdateServerInfo(ctx, repo); err != nil {
			span.Fail(err)
			ctx.ServerError("UpdateServerInfo", err)
			return
		}
		h.sendFile(ctx, "text/plain; charset=utf-8", "info/refs")
		return
	}

	gitCmdEnvs := prepareGitCmdEnvs(ctx, h)
	cmd := prepareGitCmdWithAllowedService(h.serviceType, []string{ServiceTypeUploadPack, ServiceTypeReceivePack})
	if cmd == nil {
		span.Refuse("unknown_service")
		ctx.Resp.WriteHeader(http.StatusBadRequest)
		return
	}

	ctx.Resp.Header().Set("Content-Type", fmt.Sprintf("application/x-git-%s-advertisement", h.serviceType))

	repoExists, err := git.IsRepositoryExist(ctx, repo)
	if err != nil {
		span.Fail(err)
		ctx.ServerError("IsRepositoryExist", err)
		return
	}

	if !repoExists {
		ctx.Resp.WriteHeader(http.StatusOK)
		// error-line = PKT-LINE("ERR" SP explanation-text)
		errMsg := "repository doesn't exist"
		if h.isWiki {
			errMsg = "wiki doesn't exist, please initialize the wiki by creating a new page first"
			span.Refuse("wiki_not_initialized")
		} else {
			span.Fail(fmt.Errorf("git storage missing for repository %d", h.repo.ID))
		}
		_ = pktLineWriteText(ctx.Resp, "ERR "+errMsg)
		return
	}

	cmd = cmd.AddArguments("--stateless-rpc", "--advertise-refs", ".").WithEnv(gitCmdEnvs)
	refs, _, err := cmd.WithRepo(repo).RunStdBytes(ctx)
	if err != nil {
		span.Fail(err)
		ctx.ServerError("RunGitServiceAdvertiseRefs", err)
		return
	}

	// https://git-scm.com/docs/gitprotocol-pack
	ctx.Resp.WriteHeader(http.StatusOK)
	_ = pktLineWriteText(ctx.Resp, "# service=git-"+h.serviceType)
	_ = pktLineWriteFlush(ctx.Resp)
	_, _ = ctx.Resp.Write(refs)
}

// GetTextFile implements Git dumb HTTP
func GetTextFile(p string) func(*context.Context) {
	return func(ctx *context.Context) {
		span := startGitHTTP(ctx, "")
		defer span.End()
		h := httpBase(ctx, span)
		if h != nil {
			setHeaderNoCache(ctx)
			file := ctx.PathParam("file")
			if file != "" {
				h.sendFile(ctx, "text/plain", "objects/info/"+file)
			} else {
				h.sendFile(ctx, "text/plain", p)
			}
		}
	}
}

// GetInfoPacks implements Git dumb HTTP
func GetInfoPacks(ctx *context.Context) {
	span := startGitHTTP(ctx, "")
	defer span.End()
	h := httpBase(ctx, span)
	if h != nil {
		setHeaderCacheForever(ctx)
		h.sendFile(ctx, "text/plain; charset=utf-8", "objects/info/packs")
	}
}

// GetLooseObject implements Git dumb HTTP
func GetLooseObject(ctx *context.Context) {
	span := startGitHTTP(ctx, "")
	defer span.End()
	h := httpBase(ctx, span)
	if h != nil {
		setHeaderCacheForever(ctx)
		h.sendFile(ctx, "application/x-git-loose-object", fmt.Sprintf("objects/%s/%s",
			ctx.PathParam("head"), ctx.PathParam("hash")))
	}
}

// GetPackFile implements Git dumb HTTP
func GetPackFile(ctx *context.Context) {
	span := startGitHTTP(ctx, "")
	defer span.End()
	h := httpBase(ctx, span)
	if h != nil {
		setHeaderCacheForever(ctx)
		h.sendFile(ctx, "application/x-git-packed-objects", "objects/pack/pack-"+ctx.PathParam("file")+".pack")
	}
}

// GetIdxFile implements Git dumb HTTP
func GetIdxFile(ctx *context.Context) {
	span := startGitHTTP(ctx, "")
	defer span.End()
	h := httpBase(ctx, span)
	if h != nil {
		setHeaderCacheForever(ctx)
		h.sendFile(ctx, "application/x-git-packed-objects-toc", "objects/pack/pack-"+ctx.PathParam("file")+".idx")
	}
}
