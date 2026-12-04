package core

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"
)

func sharedPermissionLabel(permission SharedChatPermission) MsgKey {
	switch permission {
	case SharedChatPermissionWorkspace:
		return MsgSharedPermissionWorkspace
	case SharedChatPermissionReadOnly:
		return MsgSharedPermissionReadOnly
	default:
		return MsgSharedPermissionInherited
	}
}

func (e *Engine) cmdSharedPermissions(p Platform, msg *Message, args []string) {
	menu := e.sharedMenu(msg.SessionKey)
	menu.mu.Lock()
	defer menu.mu.Unlock()
	live, session, enabled := e.activeSharedLive(p, msg)
	agent, supported := live.(SharedLivePermissionAgent)
	if !enabled || !supported {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedPermissionUnavailable))
		return
	}
	menu.mode = ""
	var permission SharedChatPermission
	if len(args) == 1 {
		permission = SharedChatPermission(strings.ToLower(args[0]))
	}
	if permission != SharedChatPermissionWorkspace && permission != SharedChatPermissionReadOnly {
		current := e.i18n.T(sharedPermissionLabel(session.sharedChatSettings().Permission))
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgSharedPermissionUsage, current))
		return
	}

	reply := MsgSharedPermissionSaved
	threadID := session.GetAgentSessionID()
	if threadID == "" || threadID == ContinueSession {
		reply = MsgSharedPermissionDeferred
	} else {
		ctx, cancel := context.WithTimeout(e.ctx, 12*time.Second)
		defer cancel()
		if err := agent.SetSharedLivePermission(ctx, threadID, permission); errors.Is(err, ErrSharedLivePermissionDeferred) {
			reply = MsgSharedPermissionDeferred
		} else if err != nil {
			slog.Warn("set shared Codex chat permission", "project", e.name, "error", err)
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedLivePreferenceFailed))
			return
		}
	}
	session.setSharedChatPermission(permission)
	e.sessions.Save()
	e.reply(p, msg.ReplyCtx, e.i18n.Tf(reply, e.i18n.T(sharedPermissionLabel(permission))))
}
