// Copyright 2018 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package private

import (
	"net/http"
	"regexp"
	"strconv"

	asymkey_model "gitea.dev/models/asymkey"
	deploykey_model "gitea.dev/models/deploykey"
	"gitea.dev/modules/timeutil"
	"gitea.dev/services/context"

	"go.opentelemetry.io/otel/attribute"
)

// UpdatePublicKeyInRepo update public key and deploy key updates
func UpdatePublicKeyInRepo(ctx *context.PrivateContext) {
	keyID := ctx.PathParamInt64("id")
	repoID := ctx.PathParamInt64("repoid")
	op := startPrivateOp(ctx, "ssh_key_use_record", attribute.Int64("ssh_key_id", keyID), attribute.Int64("repo_id", repoID), attribute.Int64("ssh_key_use_unix", int64(timeutil.TimeStampNow())))
	defer op.end()
	if err := asymkey_model.UpdatePublicKeyUpdated(ctx, keyID); err != nil {
		op.failPrivatef("%v", err)
		return
	}
	if key, err := asymkey_model.GetPublicKeyByID(ctx, keyID); err == nil {
		op.setPrivateAttrs(attribute.Int("ssh_key_type", int(key.Type)), attribute.Int64("ssh_key_updated_unix_after", int64(key.UpdatedUnix)))
	} else {
		op.recordPrivateError(err)
	}

	deployKey, err := deploykey_model.GetDeployKeyByRepoPublicKey(ctx, repoID, keyID)
	if err != nil {
		if deploykey_model.IsErrDeployKeyNotExist(err) {
			op.setPrivateOutcome("recorded")
			ctx.PlainText(http.StatusOK, "success")
			return
		}
		op.failPrivatef("%v", err)
		return
	}
	op.setPrivateAttrs(attribute.Int64("deploy_key_id", deployKey.ID), attribute.Int64("deploy_key_repo_id", deployKey.RepoID), attribute.Int64("deploy_key_key_id", deployKey.KeyID))
	if err = deploykey_model.UpdateDeployKeyLastUsed(ctx, deployKey.ID); err != nil {
		op.failPrivatef("%v", err)
		return
	}
	if after, err := deploykey_model.GetDeployKeyByID(ctx, repoID, deployKey.ID); err == nil {
		op.setPrivateAttrs(attribute.Int64("deploy_key_updated_unix_after", int64(after.UpdatedUnix)))
	} else {
		op.recordPrivateError(err)
	}

	op.setPrivateOutcome("recorded_with_deploy_key")
	ctx.PlainText(http.StatusOK, "success")
}

func AuthorizedPublicKeyForSSH(ctx *context.PrivateContext) {
	content := ctx.FormString("content")
	op := startPrivateOp(ctx, "ssh_authorized_key_lookup", attribute.Int("ssh_key_content_length", len(content)))
	defer op.end()
	publicKey, err := asymkey_model.SearchPublicKeyForSSH(ctx, content)
	if err != nil {
		if asymkey_model.IsErrKeyNotExist(err) {
			op.refusePrivateAs500("refused_unknown_key", err.Error()) // sshd asks about every key a client offers: an unknown one is the client's, not ours
			return
		}
		op.failPrivatef("%v", err)
		return
	}
	op.setPrivateAttrs(attribute.Int64("ssh_key_id", publicKey.ID), attribute.String("ssh_key_kind", sshKeyTypeName(publicKey.Type)))

	authorizedString, err := asymkey_model.AuthorizedStringForKey(publicKey)
	if err != nil {
		op.failPrivatef("%v", err)
		return
	}
	op.setPrivateAttrs(attribute.Int64("authorized_key_id", authorizedLineKeyID(authorizedString)))
	op.setPrivateOutcome("found")
	ctx.PlainText(http.StatusOK, authorizedString)
}

var authorizedLineKeyIDRegexp = regexp.MustCompile(` serv key-(\d+)"`)

// authorizedLineKeyID reads the key id back from the "serv key-<id>" command of an authorized_keys line, 0 when it has none
func authorizedLineKeyID(line string) int64 {
	m := authorizedLineKeyIDRegexp.FindStringSubmatch(line)
	if m == nil {
		return 0
	}
	id, _ := strconv.ParseInt(m[1], 10, 64)
	return id
}
