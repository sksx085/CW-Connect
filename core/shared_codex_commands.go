package core

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"unicode"
	"unicode/utf8"
)

var sharedCodexShortcuts = map[string]string{
	"@goal":      "/goal",
	"@resume":    "/resume",
	"@rename":    "/rename",
	"@compact":   "/compact",
	"@now":       "/now",
	"@status":    "/status",
	"@model":     "/switch_model",
	"@reasoning": "/switch_reasoning",
}

func sharedCodexCommandLine(text string) (word, rest string) {
	i := strings.IndexFunc(text, unicode.IsSpace)
	if i < 0 {
		return strings.ToLower(text), ""
	}
	return strings.ToLower(text[:i]), strings.TrimSpace(text[i:])
}

func (e *Engine) sharedCodexShortcut(p Platform, msg *Message, content string) string {
	if !strings.HasPrefix(content, "@") && !strings.HasPrefix(content, "/") {
		return content
	}
	word, rest := sharedCodexCommandLine(content)
	target := sharedCodexShortcuts[word]
	if word == "/goal" || word == "/rename" {
		target = word
	}
	if target == "" || len(msg.Images)+len(msg.Files) > 0 {
		return content
	}
	if _, enabled := e.sharedWorkflow(p, msg.UserID); !enabled {
		return content
	}
	return strings.TrimSpace(target + " " + rest)
}

func (e *Engine) cmdSharedCodexHelp(p Platform, msg *Message) {
	entries := []struct {
		id, usage string
		meaning   MsgKey
	}{
		{"switch_chat", "`/resume`", MsgSharedCodexResumeHelp},
		{"now", "`/now`", MsgSharedCodexNowHelp},
		{"status", "`/status`", MsgSharedCodexStatusHelp},
		{"history", "`/history`", MsgSharedCodexHistoryHelp},
		{"new", "`/new`", MsgSharedCodexNewHelp},
		{"switch_model", "`@model`", MsgSharedCodexModelHelp},
		{"switch_reasoning", "`@reasoning`", MsgSharedCodexReasoningHelp},
	}
	root, _ := e.sharedWorkflow(p, msg.UserID)
	var hostID string
	if session := e.sessions.FindByID(e.sessions.ActiveSessionID(msg.SessionKey)); session != nil {
		hostID = session.sharedChatSettings().Host
	}
	agent, _ := sharedChatHost(root, hostID)
	live, _ := liveChatAgent(agent)
	var list strings.Builder
	list.WriteString(e.i18n.T(MsgSharedCodexHelpTitle))
	if _, supported := live.(SharedGoalAgent); supported && !e.commandDisabledFor(msg.UserID, "goal") {
		list.WriteString("\n\n" + e.i18n.T(MsgSharedGoalUsage) + "\n")
	}
	if _, supported := live.(SharedLiveMaintenanceAgent); supported {
		if !e.commandDisabledFor(msg.UserID, "name") {
			list.WriteString("\n" + e.i18n.T(MsgSharedRenameUsage))
		}
		if !e.commandDisabledFor(msg.UserID, "compress") {
			list.WriteString("\n" + e.i18n.T(MsgSharedCodexCompactHelp))
		}
	}
	for _, entry := range entries {
		if !e.commandDisabledFor(msg.UserID, entry.id) &&
			(entry.id != "switch_reasoning" || !e.commandDisabledFor(msg.UserID, "reasoning")) {
			fmt.Fprintf(&list, "\n%s · %s", entry.usage, e.i18n.T(entry.meaning))
		}
	}
	e.reply(p, msg.ReplyCtx, list.String())
}

func (e *Engine) cmdSharedGoal(p Platform, msg *Message, input string) {
	action, objective := sharedCodexCommandLine(input)
	switch action {
	case "", "show":
		action = "show"
		if objective != "" {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedGoalUsage))
			return
		}
	case "pause", "resume", "clear":
		if objective != "" {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedGoalUsage))
			return
		}
	case "set", "edit":
		if objective == "" {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedGoalUsage))
			return
		}
	default:
		action, objective = "set", input
	}
	if utf8.RuneCountInString(objective) > 4000 {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedGoalTooLong))
		return
	}

	menu := e.sharedMenu(msg.SessionKey)
	menu.mu.Lock()
	defer menu.mu.Unlock()
	live, session, _ := e.activeSharedLive(p, msg)
	agent, supported := live.(SharedGoalAgent)
	if !supported {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedCodexCommandUnavailable))
		return
	}
	thread := session.GetAgentSessionID()
	if thread == "" || thread == ContinueSession {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedNowEmpty))
		return
	}

	ctx, cancel := context.WithTimeout(e.ctx, sharedLiveRequestTimeout)
	defer cancel()
	goal, err := agent.ReadSharedGoal(ctx, thread)
	if err != nil {
		e.replySharedCodexCommandError(p, msg, "goal", err)
		return
	}
	switch {
	case action == "show":
		e.replySharedGoal(p, msg, goal)
		return
	case action != "set" && goal == nil:
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedGoalEmpty))
		return
	case action == "set" && goal != nil:
		if goal.Objective == objective {
			e.replySharedGoal(p, msg, goal)
		} else {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedGoalEditExisting)+"\n\n"+e.sharedGoalSummary(goal))
		}
		return
	case action == "clear":
		cleared, err := agent.ClearSharedGoal(ctx, thread)
		if err != nil {
			e.replySharedCodexCommandError(p, msg, "goal", err)
		} else if cleared {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedGoalCleared))
		} else {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedGoalEmpty))
		}
		return
	}

	update := SharedGoalUpdate{Objective: objective, Status: "active", Activate: action == "set" || action == "resume"}
	if action == "edit" {
		update.Status = goal.Status
	}
	if action == "pause" {
		update.Status = "paused"
	}
	if update.Status == "active" {
		menu.deliveryMu.Lock()
		defer menu.deliveryMu.Unlock()
		if err := e.prepareSharedControlWatch(ctx, p, msg, session, live); err != nil {
			e.replySharedCodexCommandError(p, msg, "goal", err)
			return
		}
	}
	result, err := agent.UpdateSharedGoal(ctx, thread, session.sharedChatSettings(), update)
	if err != nil {
		e.replySharedCodexCommandError(p, msg, "goal", err)
		return
	}
	e.replySharedGoal(p, msg, &result)
}

func (e *Engine) replySharedGoal(p Platform, msg *Message, goal *SharedChatGoal) {
	if goal == nil {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedGoalEmpty))
		return
	}
	e.reply(p, msg.ReplyCtx, e.sharedGoalSummary(goal))
}

func (e *Engine) sharedGoalSummary(goal *SharedChatGoal) string {
	var status MsgKey
	switch goal.Status {
	case "active":
		status = MsgSharedGoalActive
	case "paused":
		status = MsgSharedGoalPaused
	case "blocked":
		status = MsgSharedGoalBlocked
	case "complete":
		status = MsgSharedGoalComplete
	case "usageLimited", "budgetLimited":
		status = MsgSharedGoalLimited
	default:
		status = MsgSharedGoalUnknown
	}
	usage := fmt.Sprint(goal.TokensUsed)
	if goal.TokenBudget != nil {
		usage += " / " + fmt.Sprint(*goal.TokenBudget)
	}
	return e.i18n.Tf(MsgSharedGoalSummary, e.i18n.T(status), goal.Objective, usage)
}

func (e *Engine) cmdSharedRename(p Platform, msg *Message, name string) bool {
	if _, enabled := e.sharedWorkflow(p, msg.UserID); !enabled {
		return false
	}
	menu := e.sharedMenu(msg.SessionKey)
	menu.mu.Lock()
	defer menu.mu.Unlock()
	live, session, _ := e.activeSharedLive(p, msg)
	agent, supported := live.(SharedLiveMaintenanceAgent)
	if !supported {
		return false
	}
	if name == "" {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedRenameUsage))
		return true
	}
	thread := session.GetAgentSessionID()
	if thread == "" || thread == ContinueSession {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedNowEmpty))
		return true
	}
	name = strings.Join(strings.Fields(name), " ")
	ctx, cancel := context.WithTimeout(e.ctx, sharedLiveRequestTimeout)
	defer cancel()
	if err := agent.RenameSharedChat(ctx, thread, name); err != nil {
		e.replySharedCodexCommandError(p, msg, "rename", err)
		return true
	}
	session.SetName(name)
	e.sessions.Save()
	e.ensureSharedLiveWatch(p, msg, session, live, nil)
	e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgSharedRenameDone, sharedOneLine(name, 80)))
	return true
}

func (e *Engine) cmdSharedCompact(p Platform, msg *Message, args []string) bool {
	if _, enabled := e.sharedWorkflow(p, msg.UserID); !enabled {
		return false
	}
	menu := e.sharedMenu(msg.SessionKey)
	menu.mu.Lock()
	defer menu.mu.Unlock()
	live, session, _ := e.activeSharedLive(p, msg)
	agent, supported := live.(SharedLiveMaintenanceAgent)
	if !supported {
		return false
	}
	if len(args) > 0 {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedCodexCompactHelp))
		return true
	}
	thread := session.GetAgentSessionID()
	if thread == "" || thread == ContinueSession {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedNowEmpty))
		return true
	}
	menu.deliveryMu.Lock()
	defer menu.deliveryMu.Unlock()
	ctx, cancel := context.WithTimeout(e.ctx, sharedLiveRequestTimeout)
	defer cancel()
	err := e.prepareSharedControlWatch(ctx, p, msg, session, live)
	if err == nil {
		err = agent.CompactSharedChat(ctx, thread, session.sharedChatSettings())
	}
	if err != nil {
		e.replySharedCodexCommandError(p, msg, "compact", err)
	} else {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgCompressing))
	}
	return true
}

func (e *Engine) prepareSharedControlWatch(ctx context.Context, p Platform, msg *Message, session *Session, live SharedLiveChatAgent) error {
	thread := session.GetAgentSessionID()
	key := sharedLiveWatchKey{peer: msg.SessionKey, host: session.sharedChatSettings().Host, thread: thread}
	var baseline *SharedLiveSnapshot
	if _, watching := e.sharedLiveWatches.Load(key); !watching {
		snapshot, err := live.ReadSharedLive(ctx, thread)
		if err != nil {
			return err
		}
		baseline = &snapshot
	}
	e.ensureSharedLiveWatch(p, msg, session, live, baseline)
	return nil
}

func (e *Engine) replySharedCodexCommandError(p Platform, msg *Message, command string, err error) {
	slog.Warn("shared Codex command failed", "project", e.name, "command", command, "error", err)
	key := MsgSharedCodexCommandFailed
	switch {
	case errors.Is(err, ErrSharedCodexCommandUnavailable):
		key = MsgSharedCodexCommandUnavailable
	case errors.Is(err, ErrSharedCodexCommandBusy):
		key = MsgSharedCodexCommandBusy
	case errors.Is(err, ErrSharedLiveDaemonStalled):
		key = MsgSharedLiveDaemonStalled
	case errors.Is(err, ErrSharedLiveOtherWriter):
		key = MsgSharedCodexCommandOtherWriter
	}
	e.reply(p, msg.ReplyCtx, e.i18n.T(key))
}
