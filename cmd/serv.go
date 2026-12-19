// Copyright 2014 The Gogs Authors. All rights reserved.
// Copyright 2016 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"

	asymkey_model "gitea.dev/models/asymkey"
	git_model "gitea.dev/models/git"
	"gitea.dev/models/perm"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/modules/git"
	"gitea.dev/modules/git/gitcmd"
	"gitea.dev/modules/json"
	"gitea.dev/modules/lfstransfer"
	"gitea.dev/modules/log"
	"gitea.dev/modules/pprof"
	"gitea.dev/modules/private"
	"gitea.dev/modules/process"
	repo_module "gitea.dev/modules/repository"
	"gitea.dev/modules/setting"
	"gitea.dev/services/agit"
	"gitea.dev/services/lfs"

	"github.com/kballard/go-shellquote"
	"github.com/urfave/cli/v3"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

func newServCommand() *cli.Command {
	return &cli.Command{
		Name:        "serv",
		Usage:       "(internal) Should only be called by SSH shell",
		Description: "Serv provides access auth for repositories",
		Hidden:      true, // Internal commands shouldn't be visible in help
		Before:      PrepareConsoleLoggerLevel(log.FATAL),
		Action:      runServ,
		Flags: []cli.Flag{
			&cli.BoolFlag{
				Name: "enable-pprof",
			},
			&cli.BoolFlag{
				Name: "debug",
			},
		},
	}
}

func setup(ctx context.Context, debug bool) {
	if debug {
		setupConsoleLogger(log.TRACE, false, os.Stderr)
	} else {
		setupConsoleLogger(log.FATAL, false, os.Stderr)
	}
	setting.MustInstalled()
	if _, err := os.Stat(setting.RepoRootPath); err != nil {
		failSpan(ctx, fail(ctx, "Unable to access repository path", "Unable to access repository path %q, err: %v", setting.RepoRootPath, err))
		return
	}
	if err := git.InitSimple(); err != nil {
		failSpan(ctx, fail(ctx, "Failed to init git", "Failed to init git, err: %v", err))
	}
}

// failSpan makes a setup failure the command carries on from loud on the command's span
func failSpan(ctx context.Context, err error) {
	msg := err.Error()
	if fe, ok := errors.AsType[failError](err); ok {
		msg = fe.msg
	}
	span := trace.SpanFromContext(ctx)
	span.RecordError(errors.New(msg))
	span.SetStatus(codes.Error, msg)
}

// fail prints message to stdout, it's mainly used for git serv and git hook commands.
// The output will be passed to git client and shown to user.
func fail(ctx context.Context, userMessage, logMsgFmt string, args ...any) error {
	if userMessage == "" {
		userMessage = "Internal Server Error (no specific error)"
	}

	// There appears to be a chance to cause a zombie process and failure to read the Exit status
	// if nothing is outputted on stdout.
	_, _ = fmt.Fprintln(os.Stdout, "")
	// add extra empty lines to separate our message from other git errors to get more attention
	_, _ = fmt.Fprintln(os.Stderr, "error:")
	_, _ = fmt.Fprintln(os.Stderr, "error:", userMessage)
	_, _ = fmt.Fprintln(os.Stderr, "error:")

	if logMsgFmt != "" {
		logMsg := fmt.Sprintf(logMsgFmt, args...)
		if !setting.IsProd {
			_, _ = fmt.Fprintln(os.Stderr, "Gitea:", logMsg)
		}
		if unicode.IsPunct(rune(userMessage[len(userMessage)-1])) {
			logMsg = userMessage + " " + logMsg
		} else {
			logMsg = userMessage + ". " + logMsg
		}
		_ = private.SSHLog(ctx, true, logMsg)
		return failError{msg: logMsg}
	}
	return failError{msg: userMessage}
}

// handleCliResponseExtra handles the extra response from the cli sub-commands
// If there is a user message it will be printed to stdout
// If the command failed it will return an error (the error will be printed by cli framework)
func handleCliResponseExtra(extra private.ResponseExtra) error {
	if extra.UserMsg != "" {
		_, _ = fmt.Fprintln(os.Stdout, extra.UserMsg)
	}
	if extra.HasError() {
		return cli.Exit(extra.Error, 1)
	}
	return nil
}

// getAccessMode maps an SSH git/LFS verb to the access mode it requires, with
// ok=false for an unrecognised verb. Callers MUST reject the request when ok is
// false: AccessModeNone would otherwise pass the `userMode < mode` permission
// check in routers/private/serv.go and grant access.
func getAccessMode(verb, lfsVerb string) (mode perm.AccessMode, ok bool) {
	switch verb {
	case git.CmdVerbUploadPack, git.CmdVerbUploadArchive:
		return perm.AccessModeRead, true
	case git.CmdVerbReceivePack:
		return perm.AccessModeWrite, true
	case git.CmdVerbLfsAuthenticate, git.CmdVerbLfsTransfer:
		switch lfsVerb {
		case git.CmdSubVerbLfsUpload:
			return perm.AccessModeWrite, true
		case git.CmdSubVerbLfsDownload:
			return perm.AccessModeRead, true
		}
	}
	return perm.AccessModeNone, false
}

func runServ(ctx context.Context, c *cli.Command) (err error) {
	cmd := os.Getenv("SSH_ORIGINAL_COMMAND")
	ctx, span := tracer.Start(ctx, "ssh_serv", trace.WithAttributes(
		attribute.String("ssh_key_arg", c.Args().First()),
		attribute.Bool("ssh_has_command", cmd != ""),
	))
	var outcome string
	defer func() { endSpan(span, outcome, err) }()

	// FIXME: This needs to internationalised
	setup(ctx, c.Bool("debug"))

	if setting.SSH.Disabled {
		cprintln(c, "Gitea: SSH has been disabled")
		outcome = "skipped_ssh_disabled"
		return nil
	}

	if c.NArg() < 1 {
		if err := cli.ShowSubcommandHelp(c); err != nil {
			cprintf(c, "error showing subcommand help: %v\n", err)
		}
		outcome = "skipped_no_key_arg"
		return nil
	}

	defer func() {
		if r := recover(); r != nil {
			err = fail(ctx, "Internal Server Error", "Panic: %v\n%s", r, log.Stack(2))
			outcome = ""
		}
	}()

	keys := strings.Split(c.Args().First(), "-")
	if len(keys) != 2 || keys[0] != "key" {
		outcome = "refused_key_format"
		return fail(ctx, "Key ID format error", "Invalid key argument: %s", c.Args().First())
	}
	keyID, err := strconv.ParseInt(keys[1], 10, 64)
	if err != nil {
		outcome = "refused_key_format"
		return fail(ctx, "Key ID parsing error", "Invalid key argument: %s", c.Args().Get(1))
	}
	span.SetAttributes(attribute.Int64("ssh_key_id", keyID))

	if len(cmd) == 0 {
		key, user, err := private.ServNoCommand(ctx, keyID)
		if err != nil {
			return fail(ctx, "Key check failed", "Failed to check provided key: %v", err)
		}
		span.SetAttributes(attribute.Int64("ssh_key_id_resolved", key.ID))
		outcome = "done_greeting"
		var authSuccessMsg string
		switch key.Type {
		case asymkey_model.KeyTypeDeploy:
			authSuccessMsg = "Hi there! You've successfully authenticated with an SSH deploy key."
		case asymkey_model.KeyTypePrincipal:
			authSuccessMsg = "Hi there! You've successfully authenticated with the SSH principal " + key.Content + "."
		default:
			authSuccessMsg = "Hi there, " + user.Name + "! You've successfully authenticated with the SSH key named " + key.Name + "."
		}
		_, _ = fmt.Fprintf(c.ErrWriter, "%s\n%s",
			authSuccessMsg,
			"Gitea does not provide shell access. If this is unexpected, please setup Gitea under another SSH user or use container to deploy.",
		)
		return nil
	} else if c.Bool("debug") {
		log.Debug("SSH_ORIGINAL_COMMAND: %s", os.Getenv("SSH_ORIGINAL_COMMAND"))
	}

	sshCmdArgs, err := shellquote.Split(cmd)
	if err != nil {
		outcome = "refused_command_format"
		return fail(ctx, "Error parsing arguments", "Failed to parse arguments: %v", err)
	}

	if len(sshCmdArgs) < 2 {
		if git.DefaultFeatures().SupportProcReceive {
			// for AGit Flow
			if cmd == "ssh_info" {
				cprintf(c, "%s", agit.SshInfoJson)
				outcome = "done_ssh_info"
				return nil
			}
		}
		outcome = "refused_command_format"
		return fail(ctx, "Too few arguments", "Too few arguments in cmd: %s", cmd)
	}
	span.SetAttributes(attribute.String("git_service", sshCmdArgs[0]))

	var reqOwnerName, reqRepoName string
	{
		var ok bool
		reqRepoPath := strings.TrimPrefix(sshCmdArgs[1], "/")
		reqOwnerName, reqRepoName, ok = strings.Cut(reqRepoPath, "/")
		if !ok {
			outcome = "refused_repo_path"
			return fail(ctx, "Invalid repository path", "Invalid repository path: %v", reqRepoPath)
		}
		reqRepoName = strings.TrimSuffix(reqRepoName, ".git") // "the-repo-name" or "the-repo-name.wiki"
	}

	if !repo_model.IsValidSSHAccessRepoName(reqRepoName) {
		outcome = "refused_repo_path"
		return fail(ctx, "Invalid repo name", "Invalid repo name: %s", reqRepoName)
	}

	if c.Bool("enable-pprof") {
		stopProfiler, err := pprof.DumpPprofForUsername(setting.PprofDataPath, reqOwnerName)
		if err != nil {
			return fail(ctx, "Unable to start pprof profiler", "Unable to start pprof profile: %v", err)
		}
		defer stopProfiler()
	}

	verb, lfsVerb := sshCmdArgs[0], ""
	if !git.IsAllowedVerbForServe(verb) {
		outcome = "refused_unknown_verb"
		return fail(ctx, "Unknown git command", "Unknown git command %s", verb)
	}

	if git.IsAllowedVerbForServeLfs(verb) {
		span.SetAttributes(
			attribute.Bool("lfs_server_enabled", setting.LFS.StartServer),
			attribute.Bool("lfs_allow_pure_ssh", setting.LFS.AllowPureSSH),
		)
		if !setting.LFS.StartServer {
			outcome = "refused_lfs_disabled"
			return fail(ctx, "LFS Server is not enabled", "")
		}
		if verb == git.CmdVerbLfsTransfer && !setting.LFS.AllowPureSSH {
			outcome = "refused_lfs_disabled"
			return fail(ctx, "LFS SSH transfer is not enabled", "")
		}
		if len(sshCmdArgs) > 2 {
			lfsVerb = sshCmdArgs[2]
		}
		span.SetAttributes(attribute.String("lfs_operation", lfsVerb))
	}

	requestedMode, ok := getAccessMode(verb, lfsVerb)
	if !ok {
		outcome = "refused_unknown_verb"
		return fail(ctx, "Unknown git command", "Unknown git command %s %s", verb, lfsVerb)
	}
	span.SetAttributes(attribute.Int64("access_mode_required", int64(requestedMode)))

	results, extra := private.ServCommand(ctx, keyID, reqOwnerName, reqRepoName, requestedMode, verb, lfsVerb)
	if extra.HasError() {
		outcome = refusedByServer(span, extra)
		return fail(ctx, extra.UserMsg, "ServCommand failed: %s", extra.Error)
	}
	span.SetAttributes(
		attribute.Int64("ssh_key_id_resolved", results.PublicKeyID),
		attribute.Int64("actor_id", results.UserID),
		attribute.Int64("repo_id", results.RepoID),
		attribute.Bool("is_wiki", results.IsWiki),
	)

	// LFS SSH protocol
	if verb == git.CmdVerbLfsTransfer {
		if results.IsWiki {
			outcome = "refused_lfs_wiki"
			return fail(ctx, "LFS Transfer is not supported for wikis", "")
		}
		token, err := lfs.GetLFSAuthTokenWithBearer(lfs.AuthTokenOptions{Op: lfsVerb, UserID: results.UserID, UserExtDoerData: results.UserExtDoerData, RepoID: results.RepoID})
		if err != nil {
			return err
		}
		return lfstransfer.Main(ctx, results.OwnerName, results.RepoName, lfsVerb, token)
	}

	// LFS token authentication
	if verb == git.CmdVerbLfsAuthenticate {
		if results.IsWiki {
			outcome = "refused_lfs_wiki"
			return fail(ctx, "LFS Authenticate is not supported for wikis", "")
		}
		lfsTokenHref := fmt.Sprintf("%s%s/%s.git/info/lfs", setting.AppURL, url.PathEscape(results.OwnerName), url.PathEscape(results.RepoName))

		token, err := lfs.GetLFSAuthTokenWithBearer(lfs.AuthTokenOptions{Op: lfsVerb, UserID: results.UserID, UserExtDoerData: results.UserExtDoerData, RepoID: results.RepoID})
		if err != nil {
			return err
		}

		tokenAuthentication := &git_model.LFSTokenResponse{
			Header: make(map[string]string),
			Href:   lfsTokenHref,
		}
		tokenAuthentication.Header["Authorization"] = token

		enc := json.NewEncoder(os.Stdout)
		err = enc.Encode(tokenAuthentication)
		if err != nil {
			return fail(ctx, "Failed to encode LFS json response", "Failed to encode LFS json response: %v", err)
		}
		return nil
	}

	var command *process.Cmd
	gitBinPath := filepath.Dir(gitcmd.GitExecutable) // e.g. /usr/bin
	gitBinVerb := filepath.Join(gitBinPath, verb)    // e.g. /usr/bin/git-upload-pack
	if _, err := os.Stat(gitBinVerb); err != nil {
		// if the command "git-upload-pack" doesn't exist, try to split "git-upload-pack" to use the sub-command with git
		// ps: Windows only has "git.exe" in the bin path, so Windows always uses this way
		verbFields := strings.SplitN(verb, "-", 2)
		if len(verbFields) == 2 {
			// use git binary with the sub-command part: "C:\...\bin\git.exe", "upload-pack", ...
			command = process.CommandContext(ctx, gitcmd.GitExecutable, verbFields[1], results.RepoStoragePath)
		}
	}
	if command == nil {
		// by default, use the verb (it has been checked above by allowedCommands)
		command = process.CommandContext(ctx, gitBinVerb, results.RepoStoragePath)
	}

	command.Dir = setting.RepoRootPath
	command.Stdout = os.Stdout
	command.Stdin = os.Stdin
	command.Stderr = os.Stderr
	command.Env = append(command.Env, os.Environ()...)
	command.Env = append(command.Env,
		repo_module.EnvRepoIsWiki+"="+strconv.FormatBool(results.IsWiki),

		repo_module.EnvRepoUsername+"="+results.OwnerName,
		repo_module.EnvRepoName+"="+results.RepoName,
		repo_module.EnvRepoID+"="+strconv.FormatInt(results.RepoID, 10),

		repo_module.EnvKeyID+"="+strconv.FormatInt(results.PublicKeyID, 10),

		repo_module.EnvPusherID+"="+strconv.FormatInt(results.UserID, 10),
		repo_module.EnvPusherName+"="+results.UserName,
		repo_module.EnvPusherEmail+"="+results.UserEmail,
		repo_module.EnvPusherExtDoerData+"="+results.UserExtDoerData,

		repo_module.EnvPRID+"="+strconv.Itoa(0),

		repo_module.EnvAppURL+"="+setting.AppURL,
	)
	// to avoid breaking, here only use the minimal environment variables for the "gitea serv" command.
	// it could be re-considered whether to use the same git.CommonGitCmdEnvs() as "git" command later.
	command.Env = append(command.Env, gitcmd.CommonCmdServEnvs()...)

	if err = command.Run(); err != nil {
		return fail(ctx, "Failed to execute git command", "Failed to execute git command: %v", err)
	}

	// Update user key activity.
	if results.PublicKeyID > 0 {
		if err = private.UpdatePublicKeyLastUsed(ctx, results.PublicKeyID, results.RepoID); err != nil {
			return fail(ctx, "Failed to update public key", "UpdatePublicKeyLastUsed: %v", err)
		}
	}

	return nil
}
