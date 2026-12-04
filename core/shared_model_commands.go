package core

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

func (e *Engine) cmdSharedModel(p Platform, msg *Message, args []string) {
	root, allowed := e.sharedWorkflow(p, msg.UserID)
	current := e.sessions.GetOrCreateActive(msg.SessionKey)
	agent, configured := sharedChatHost(root, current.sharedChatSettings().Host)
	switcher, supported := agent.(ModelSwitcher)
	if allowed && !configured {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedHostUnavailable))
		return
	}
	if !allowed || !supported {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedUnavailable))
		return
	}
	if len(args) > 0 && (args[0] == "effort" || args[0] == "reasoning") {
		e.cmdSharedReasoning(p, msg, args[1:])
		return
	}
	menu := e.sharedMenu(msg.SessionKey)
	menu.mu.Lock()
	defer menu.mu.Unlock()

	arg := strings.Join(args, " ")
	switch strings.ToLower(arg) {
	case "current":
		e.reply(p, msg.ReplyCtx, e.sharedModelLabel(msg.SessionKey))
		return
	case "default", "reset", "默认", "預設":
		e.setSharedModel(p, msg, menu, "default")
		return
	case "cancel", "取消":
		menu.mode = ""
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedCancelled))
		return
	}
	if arg == "" || menu.mode != "models" || menu.modelSessionID != current.ID || time.Now().After(menu.expires) {
		ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
		defer cancel()
		menu.models, menu.offset = switcher.AvailableModels(ctx), 0
		menu.modelSessionID = current.ID
		if len(menu.models) == 0 {
			menu.mode = ""
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedReadFailed))
			return
		}
	}
	menu.mode, menu.expires = "models", time.Now().Add(sharedMenuTTL)
	if arg == "" {
		e.showSharedModels(p, msg, menu)
		return
	}
	if n, err := strconv.Atoi(arg); err == nil {
		if n < 1 || n > sharedMenuSize || menu.offset+n > len(menu.models) {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedChooseNumber))
			return
		}
		arg = menu.models[menu.offset+n-1].Name
	}
	e.setSharedModel(p, msg, menu, arg)
}

func (e *Engine) sharedModelLabel(sessionKey string) string {
	model := e.sessions.GetOrCreateActive(sessionKey).sharedChatSettings().Model
	if model == "" {
		return e.i18n.T(MsgSharedModelDefault)
	}
	return e.i18n.Tf(MsgSharedModelCurrent, model)
}

func (e *Engine) showSharedModels(p Platform, msg *Message, menu *sharedChatMenu) {
	var out strings.Builder
	out.WriteString(e.sharedModelLabel(msg.SessionKey))
	out.WriteString("\n\n" + e.i18n.T(MsgSharedModels))
	end := min(menu.offset+sharedMenuSize, len(menu.models))
	for i := menu.offset; i < end; i++ {
		m := menu.models[i]
		fmt.Fprintf(&out, "\n%d. %s", i-menu.offset+1, m.Name)
		if m.Alias != "" {
			fmt.Fprintf(&out, " · %s", m.Alias)
		}
	}
	if end < len(menu.models) {
		out.WriteString("\n\n" + e.i18n.T(MsgSharedNext))
	}
	out.WriteString("\n" + e.i18n.T(MsgSharedModelControl))
	out.WriteString("\n" + e.i18n.T(MsgSharedReasoningShortcut))
	e.reply(p, msg.ReplyCtx, out.String())
}

func (e *Engine) setSharedModel(p Platform, msg *Message, menu *sharedChatMenu, request string) {
	if e.commandDisabledFor(msg.UserID, "model") {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgCommandDisabled, "/model"))
		return
	}
	current := e.sessions.GetOrCreateActive(msg.SessionKey)
	model := ""
	if !strings.EqualFold(request, "default") && request != "默认" && request != "預設" {
		if menu.modelSessionID != current.ID {
			menu.mode = ""
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedMenuExpired))
			return
		}
		for _, option := range menu.models {
			if strings.EqualFold(request, option.Name) || strings.EqualFold(request, option.Alias) {
				model = option.Name
				break
			}
		}
		if model == "" {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedModelUnknown))
			return
		}
	}
	settings := current.sharedChatSettings()
	effort := settings.ReasoningEffort
	if effort != "" && settings.Model != model {
		root, _ := e.sharedWorkflow(p, msg.UserID)
		agent, _ := sharedChatHost(root, settings.Host)
		options, err := e.sharedReasoningOptions(agent, model)
		if err != nil || !slices.Contains(options.Efforts, effort) {
			effort = ""
		}
	}
	gen, ok := current.TryLock()
	if !ok {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedBusy))
		return
	}
	defer current.UnlockWithoutUpdate(gen)
	next := settings
	next.Model, next.ReasoningEffort = model, effort
	if !e.persistSharedLivePreference(p, msg, current, next, true, effort != settings.ReasoningEffort) {
		return
	}
	current.setSharedChatModel(model, effort)
	e.sessions.Save()
	e.cleanupInteractiveState(msg.SessionKey)
	menu.mode = ""
	result := e.i18n.T(MsgSharedModelDefault)
	if model != "" {
		result = e.i18n.Tf(MsgSharedModelChanged, model)
	}
	if settings.ReasoningEffort != "" && effort == "" {
		result += "\n" + e.i18n.T(MsgSharedReasoningResetForModel)
	}
	e.reply(p, msg.ReplyCtx, result+"\n"+e.i18n.T(MsgSharedReasoningShortcut))
}
