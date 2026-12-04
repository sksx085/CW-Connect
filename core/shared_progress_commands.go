package core

import (
	"strconv"
	"strings"
	"time"
)

const defaultSharedProgressInterval = 180 * time.Second

func (e *Engine) sharedProgressSettings(peer string) (interval time.Duration, showHint bool) {
	meta := e.sessions.GetUserMeta(peer)
	switch {
	case meta == nil:
		return defaultSharedProgressInterval, true
	case meta.SharedProgressSeconds < 0:
		return 0, false
	case meta.SharedProgressSeconds == 0:
		return defaultSharedProgressInterval, !meta.SharedProgressHintShown
	default:
		return time.Duration(meta.SharedProgressSeconds) * time.Second, !meta.SharedProgressHintShown
	}
}

func (sm *SessionManager) saveSharedProgressPreference(peer string, seconds *int) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	meta := sm.userMeta[peer]
	if meta == nil {
		meta = &UserMeta{}
		sm.userMeta[peer] = meta
	}
	if seconds == nil && meta.SharedProgressHintShown {
		return
	}
	if seconds != nil {
		meta.SharedProgressSeconds = *seconds
	}
	meta.SharedProgressHintShown = true
	sm.saveLocked()
}

func (e *Engine) cmdSharedProgress(p Platform, msg *Message, args []string) {
	root, allowed := e.sharedWorkflow(p, msg.UserID)
	if _, live := liveChatAgent(root); !allowed || !live {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedProgressUnavailable))
		return
	}
	var setting *int
	if len(args) == 1 {
		var seconds int
		switch value := strings.ToLower(args[0]); value {
		case "off", "关闭", "關閉":
			seconds = -1
			setting = &seconds
		case "default", "默认", "預設":
			setting = &seconds
		default:
			if n, err := strconv.ParseUint(value, 10, 31); err == nil && n > 0 {
				seconds = int(n)
				setting = &seconds
			}
		}
	}
	if setting != nil {
		e.sessions.saveSharedProgressPreference(msg.SessionKey, setting)
	}
	interval, _ := e.sharedProgressSettings(msg.SessionKey)
	status := e.i18n.T(MsgSharedProgressOff)
	if interval > 0 {
		status = e.i18n.Tf(MsgSharedProgressEvery, int(interval/time.Second))
	}
	if setting == nil {
		status += "\n" + e.i18n.T(MsgSharedProgressUsage)
	}
	e.reply(p, msg.ReplyCtx, status)
}
