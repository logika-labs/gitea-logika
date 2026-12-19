// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package ssh

import (
	"strings"

	asymkey_model "gitea.dev/models/asymkey"

	"go.opentelemetry.io/otel"
)

var tracer = otel.Tracer("gitea.dev/modules/ssh")

func keyKind(t asymkey_model.KeyType) string {
	switch t {
	case asymkey_model.KeyTypeUser:
		return "user"
	case asymkey_model.KeyTypeDeploy:
		return "deploy"
	case asymkey_model.KeyTypePrincipal:
		return "principal"
	}
	return "unknown"
}

// commandVerb is the first word of the client's command, the rest names repositories
func commandVerb(rawCmd string) string {
	verb, _, _ := strings.Cut(strings.TrimSpace(rawCmd), " ")
	if len(verb) > 64 {
		verb = verb[:64]
	}
	return verb
}
