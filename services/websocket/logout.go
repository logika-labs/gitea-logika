// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package websocket

import "context"

const eventLogout = "logout" // keep in sync with web_src/js/types.ts

func PublishLogout(userID int64, sessionID string) {
	// callers hold no context: the publish is logged on its own
	publishUserEvent(context.Background(), userID, eventLogout, func(context.Context) []byte {
		return makeEventMessage(eventLogout, sessionID, nil)
	})
}
