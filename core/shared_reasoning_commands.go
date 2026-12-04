package core

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"
)

func (e *Engine) cmdSharedReasoning(p Platform, msg *Message, args []string) {
	root, allowed := e.sharedWorkflow(p, msg.UserID)
	if !allowed {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedUnavailable))
		return
	}
	for _, command := range []string{"switch_reasoning", "reasoning"} {
		if e.commandDisabledFor(msg.UserID, command) {
			e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgCommandDisabled, "/"+command))
			return
		}
	}
	menu := e.sharedMenu(msg.SessionKey)
	menu.mu.Lock()
	defer menu.mu.Unlock()

	arg := strings.ToLower(strings.TrimSpace(strings.Join(args, " ")))
	current := e.sessions.GetOrCreateActive(msg.SessionKey)
	settings := current.sharedChatSettings()
	agent, configured := sharedChatHost(root, settings.Host)
	if !configured {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedHostUnavailable))
		return
	}
	switch arg {
	case "cancel", "取消":
		menu.mode = ""
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedCancelled))
		return
	case "default", "reset", "默认", "預設":
		e.setSharedReasoning(p, msg, menu, current, "")
		return
	}

	if arg == "" || arg == "current" || menu.mode != "reasoning" ||
		menu.reasoningSessionID != current.ID || time.Now().After(menu.expires) {
		options, err := e.sharedReasoningOptions(agent, settings.Model)
		if err != nil {
			slog.Warn("shared reasoning catalog read failed", "error", err)
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedReasoningUnavailable))
			return
		}
		if arg == "current" {
			e.reply(p, msg.ReplyCtx, e.sharedReasoningLabel(options, settings.ReasoningEffort))
			return
		}
		menu.reasoning, menu.reasoningSessionID = options, current.ID
	}
	menu.mode, menu.expires = "reasoning", time.Now().Add(sharedMenuTTL)
	if arg == "" {
		var out strings.Builder
		out.WriteString(e.sharedReasoningLabel(menu.reasoning, current.sharedChatSettings().ReasoningEffort))
		if len(menu.reasoning.Efforts) == 0 {
			out.WriteString("\n" + e.i18n.T(MsgSharedReasoningNoChoices))
		}
		for i, effort := range menu.reasoning.Efforts {
			fmt.Fprintf(&out, "\n%d. %s", i+1, effort)
		}
		out.WriteString("\n\n" + e.i18n.T(MsgSharedReasoningControl))
		e.reply(p, msg.ReplyCtx, out.String())
		return
	}
	e.chooseSharedReasoning(p, msg, menu, arg)
}

func (e *Engine) sharedReasoningOptions(agent SharedChatAgent, model string) (SharedReasoningOptions, error) {
	catalog, ok := agent.(SharedChatReasoningCatalog)
	if !ok {
		return SharedReasoningOptions{}, fmt.Errorf("agent has no shared-chat reasoning catalog")
	}
	ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
	defer cancel()
	return catalog.SharedChatReasoning(ctx, model)
}

func (e *Engine) sharedReasoningLabel(options SharedReasoningOptions, effort string) string {
	if effort != "" {
		return options.Model + "\n" + e.i18n.Tf(MsgSharedReasoningCurrent, effort)
	}
	label := e.i18n.T(MsgSharedReasoningDefault)
	if options.Default != "" {
		label += " (" + options.Default + ")"
	}
	return options.Model + "\n" + label
}

func (e *Engine) chooseSharedReasoning(p Platform, msg *Message, menu *sharedChatMenu, input string) {
	current := e.sessions.GetOrCreateActive(msg.SessionKey)
	if menu.reasoningSessionID != current.ID {
		menu.mode = ""
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedMenuExpired))
		return
	}
	value := strings.ToLower(strings.TrimSpace(input))
	switch value {
	case "default", "reset", "默认", "預設":
		e.setSharedReasoning(p, msg, menu, current, "")
		return
	}
	if number, err := strconv.Atoi(value); err == nil && number >= 1 && number <= len(menu.reasoning.Efforts) {
		value = menu.reasoning.Efforts[number-1]
	}
	if !slices.Contains(menu.reasoning.Efforts, value) {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedReasoningInvalid))
		return
	}
	e.setSharedReasoning(p, msg, menu, current, value)
}

func (e *Engine) setSharedReasoning(p Platform, msg *Message, menu *sharedChatMenu, current *Session, effort string) {
	gen, ok := current.TryLock()
	if !ok {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedBusy))
		return
	}
	defer current.UnlockWithoutUpdate(gen)
	next := current.sharedChatSettings()
	next.ReasoningEffort = effort
	if !e.persistSharedLivePreference(p, msg, current, next, false, true) {
		return
	}
	current.setSharedChatReasoningEffort(effort)
	e.sessions.Save()
	e.cleanupInteractiveState(msg.SessionKey)
	menu.mode = ""
	if effort == "" {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedReasoningDefault))
	} else {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgSharedReasoningChanged, effort))
	}
}
