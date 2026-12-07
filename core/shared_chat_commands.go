package core

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	sharedMenuSize = 8
	sharedMenuTTL  = 5 * time.Minute
)

type sharedChatMenu struct {
	mu                 sync.Mutex
	deliveryMu         sync.Mutex
	mode               string
	expires            time.Time
	offset             int
	host               SharedChatHost
	hosts              []SharedChatHost
	workspaces         []string
	models             []ModelOption
	modelSessionID     string
	reasoning          SharedReasoningOptions
	reasoningSessionID string
	query              SharedChatQuery
	page               SharedChatPage
	history            sharedHistoryView
	pendingMedia       map[string]*sharedPendingMedia
}

type sharedHistoryView struct {
	host, thread, next, remaining string
	archived                      bool
}

func (e *Engine) sharedWorkflow(p Platform, userID string) (SharedChatAgent, bool) {
	if e.multiWorkspace {
		return nil, false
	}
	return sharedChatAgent(e.agent, p, userID)
}

func (e *Engine) sharedMenu(key string) *sharedChatMenu {
	menu, _ := e.sharedChatMenus.LoadOrStore(key, &sharedChatMenu{})
	return menu.(*sharedChatMenu)
}

func (e *Engine) cmdSharedChat(p Platform, msg *Message, args []string) {
	agent, ok := e.sharedWorkflow(p, msg.UserID)
	if !ok {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedUnavailable))
		return
	}
	menu := e.sharedMenu(msg.SessionKey)
	menu.mu.Lock()
	defer menu.mu.Unlock()
	input := strings.TrimSpace(strings.Join(args, " "))
	menu.hosts = nil
	if router, ok := agent.(SharedChatHostRouter); ok {
		menu.hosts = router.SharedChatHosts()
	}
	if len(menu.hosts) > 0 && (input == "" || strings.EqualFold(input, "hosts") || input == "主机" || input == "主機") {
		menu.offset = 0
		e.showSharedHosts(p, msg, menu)
		return
	}
	menu.host = SharedChatHost{ID: e.sessions.GetOrCreateActive(msg.SessionKey).sharedChatSettings().Host}
	for _, host := range menu.hosts {
		if host.ID == menu.host.ID {
			menu.host = host
			break
		}
	}
	target, ok := sharedChatHost(agent, menu.host.ID)
	if !ok {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedHostUnavailable))
		return
	}
	e.openSharedChatMenu(p, msg, target, menu, input)
}

func (e *Engine) showSharedHosts(p Platform, msg *Message, menu *sharedChatMenu) {
	menu.mode, menu.expires = "hosts", time.Now().Add(sharedMenuTTL)
	var text strings.Builder
	text.WriteString(e.i18n.T(MsgSharedHosts))
	end := min(menu.offset+sharedMenuSize, len(menu.hosts))
	for i := menu.offset; i < end; i++ {
		fmt.Fprintf(&text, "\n%d. %s", i-menu.offset+1, e.sharedHostLabel(menu.hosts[i]))
	}
	if end < len(menu.hosts) {
		text.WriteString("\n\n" + e.i18n.T(MsgSharedNext))
	}
	text.WriteString("\n" + e.i18n.T(MsgSharedHostControl))
	e.reply(p, msg.ReplyCtx, text.String())
}

func (e *Engine) sharedHostLabel(host SharedChatHost) string {
	if label := sharedOneLine(host.Label, 48); label != "" {
		return label
	}
	return e.i18n.T(MsgSharedLocalHost)
}

func (e *Engine) cmdSharedNow(p Platform, msg *Message) {
	agent, ok := e.sharedWorkflow(p, msg.UserID)
	if !ok {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedUnavailable))
		return
	}
	active := e.sessions.FindByID(e.sessions.ActiveSessionID(msg.SessionKey))
	if active == nil {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedNowEmpty))
		return
	}
	active.mu.Lock()
	id, name, dir, hostID := active.AgentSessionID, active.Name, active.SharedChatDir, active.SharedChatHost
	active.mu.Unlock()

	title := sharedOneLine(name, 80)
	if id == "" || id == ContinueSession {
		if dir == "" && hostID == "" {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedNowEmpty))
			return
		}
		title = e.i18n.T(MsgSharedNowNew)
	} else if title == "" || title == "default" {
		title = e.i18n.T(MsgSharedUntitled) + " · " + sharedOneLine(id, 12)
	}

	host := SharedChatHost{ID: hostID, Label: hostID}
	if router, ok := agent.(SharedChatHostRouter); ok {
		for _, candidate := range router.SharedChatHosts() {
			if candidate.ID == hostID {
				host = candidate
				break
			}
		}
	}
	reply := e.i18n.Tf(MsgSharedNow, title, e.sharedHostLabel(host))
	if dir != "" {
		reply += "\n" + e.i18n.Tf(MsgSharedNowWorkDir, sharedOneLine(dir, 320))
	}
	e.reply(p, msg.ReplyCtx, reply)
}

func (e *Engine) sharedHostHeading(menu *sharedChatMenu, message MsgKey) string {
	text := e.i18n.T(message)
	if len(menu.hosts) > 0 {
		return e.sharedHostLabel(menu.host) + "\n" + text
	}
	return text
}

func (e *Engine) openSharedChatMenu(p Platform, msg *Message, agent SharedChatAgent, menu *sharedChatMenu, input string) {
	menu.expires = time.Now().Add(sharedMenuTTL)
	switch strings.ToLower(strings.TrimSpace(input)) {
	case "", "back", "返回":
		menu.mode = "home"
		e.reply(p, msg.ReplyCtx, e.sharedHostHeading(menu, MsgSharedChatHome))
	case "cancel", "取消":
		menu.mode = ""
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedCancelled))
	case "workspace", "workspaces", "工作区":
		ctx, cancel := context.WithTimeout(e.ctx, 20*time.Second)
		defer cancel()
		dirs, err := sharedChatDirectories(ctx, agent)
		if err != nil {
			e.sharedReadError(p, msg, err)
			return
		}
		menu.mode, menu.workspaces, menu.offset = "workspaces", dirs, 0
		e.showSharedWorkspacePage(p, msg, menu)
	case "recent", "all", "最近":
		e.showSharedChatPage(p, msg, agent, menu, SharedChatQuery{})
	case "archived", "archive", "归档":
		e.showSharedChatPage(p, msg, agent, menu, SharedChatQuery{Archived: true})
	default:
		e.showSharedChatPage(p, msg, agent, menu, SharedChatQuery{Keyword: strings.TrimSpace(input)})
	}
}

func sharedChatDirectories(ctx context.Context, agent SharedChatAgent) ([]string, error) {
	var dirs []string
	seen := make(map[string]bool)
	cursors := make(map[string]bool)
	query := SharedChatQuery{Limit: 100}
	for {
		page, err := agent.ListSharedChats(ctx, query)
		if err != nil {
			return nil, err
		}
		for _, chat := range page.Chats {
			if filepath.IsAbs(chat.WorkDir) && !seen[chat.WorkDir] {
				dirs = append(dirs, chat.WorkDir)
				seen[chat.WorkDir] = true
			}
		}
		if page.Next == "" {
			return dirs, nil
		}
		if cursors[page.Next] {
			return nil, fmt.Errorf("shared chat directory list repeated cursor")
		}
		cursors[page.Next] = true
		query.Cursor = page.Next
	}
}

func (e *Engine) showSharedWorkspacePage(p Platform, msg *Message, menu *sharedChatMenu) {
	var text strings.Builder
	text.WriteString(e.sharedHostHeading(menu, MsgSharedWorkspaces) + "\n")
	end := min(menu.offset+sharedMenuSize, len(menu.workspaces))
	for i := menu.offset; i < end; i++ {
		dir := menu.workspaces[i]
		fmt.Fprintf(&text, "\n%d. %s\n   %s", i-menu.offset+1, filepath.Base(dir), sharedOneLine(dir, 110))
	}
	if end < len(menu.workspaces) {
		text.WriteString("\n\n" + e.i18n.T(MsgSharedNext))
	}
	text.WriteString("\n" + e.i18n.T(MsgSharedControl))
	e.reply(p, msg.ReplyCtx, text.String())
}

func (e *Engine) showSharedChatPage(p Platform, msg *Message, agent SharedChatAgent, menu *sharedChatMenu, query SharedChatQuery) {
	query.Limit = sharedMenuSize
	ctx, cancel := context.WithTimeout(e.ctx, 12*time.Second)
	defer cancel()
	page, err := agent.ListSharedChats(ctx, query)
	if err != nil {
		e.sharedReadError(p, msg, err)
		return
	}
	menu.mode, menu.query, menu.page = "chats", query, page
	var text strings.Builder
	text.WriteString(e.sharedHostHeading(menu, MsgSharedChats))
	if query.WorkDir != "" {
		text.WriteString(" · " + sharedOneLine(filepath.Base(query.WorkDir), 45))
	}
	if len(page.Chats) == 0 {
		text.WriteString("\n" + e.i18n.T(MsgSharedNoChats))
	}
	for i, chat := range page.Chats {
		fmt.Fprintf(&text, "\n%d. %s · %s", i+1, e.sharedTitle(chat), sharedOneLine(filepath.Base(chat.WorkDir), 26))
		if chat.Live != nil && chat.Live.Status == "active" {
			text.WriteString(" · " + e.i18n.T(sharedLiveState(*chat.Live)))
		}
	}
	if page.Next != "" {
		text.WriteString("\n\n" + e.i18n.T(MsgSharedNext))
	}
	if query.WorkDir != "" && !query.Archived {
		text.WriteString("\n" + e.i18n.T(MsgSharedNewHint))
	}
	text.WriteString("\n" + e.i18n.T(MsgSharedControl))
	e.reply(p, msg.ReplyCtx, text.String())
}

func (e *Engine) sharedTitle(chat SharedChat) string {
	if title := sharedOneLine(chat.Title, 42); title != "" {
		return title
	}
	return e.i18n.T(MsgSharedUntitled)
}

func sharedOneLine(value string, limit int) string {
	runes := []rune(strings.Join(strings.Fields(value), " "))
	if len(runes) > limit {
		return string(runes[:limit]) + "…"
	}
	return string(runes)
}

func (e *Engine) handleSharedMenuReply(p Platform, msg *Message, text string) bool {
	agent, ok := e.sharedWorkflow(p, msg.UserID)
	if !ok || strings.HasPrefix(text, "/") || len(msg.Images)+len(msg.Files) > 0 {
		return false
	}
	cached, exists := e.sharedChatMenus.Load(msg.SessionKey)
	if !exists {
		return false
	}
	menu := cached.(*sharedChatMenu)
	menu.mu.Lock()
	defer menu.mu.Unlock()
	if menu.mode == "" {
		return false
	}
	text = strings.TrimSpace(text)
	if time.Now().After(menu.expires) {
		_, parseErr := strconv.Atoi(text)
		effortChoice := menu.mode == "reasoning" && slices.Contains(menu.reasoning.Efforts, strings.ToLower(text))
		menu.mode = ""
		if parseErr == nil || effortChoice {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedMenuExpired))
			return true
		}
		return false
	}
	command := "switch_chat"
	switch menu.mode {
	case "models":
		command = "switch_model"
	case "reasoning":
		command = "switch_reasoning"
	}
	if e.commandDisabledFor(msg.UserID, command) ||
		(command == "switch_reasoning" && e.commandDisabledFor(msg.UserID, "reasoning")) {
		menu.mode = ""
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgCommandDisabled, "/"+command))
		return true
	}
	menu.expires = time.Now().Add(sharedMenuTTL)
	switch strings.ToLower(text) {
	case "cancel", "取消", "取消選單":
		menu.mode = ""
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedCancelled))
		return true
	}
	back := strings.EqualFold(text, "back") || text == "返回"
	if back && len(menu.hosts) > 0 && (menu.mode == "hosts" || menu.mode == "home") {
		menu.offset = 0
		e.showSharedHosts(p, msg, menu)
		return true
	}
	if menu.mode != "hosts" && menu.mode != "models" && menu.mode != "reasoning" {
		agent, ok = sharedChatHost(agent, menu.host.ID)
		if !ok {
			menu.mode = ""
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedHostUnavailable))
			return true
		}
	}
	if back {
		e.openSharedChatMenu(p, msg, agent, menu, "")
		return true
	}
	if text == "下一页" || text == "下一頁" || strings.EqualFold(text, "next") {
		e.nextSharedMenuPage(p, msg, agent, menu)
		return true
	}
	if menu.mode == "reasoning" {
		e.chooseSharedReasoning(p, msg, menu, text)
		return true
	}
	if n, err := strconv.Atoi(text); err == nil && n > 0 {
		if e.chooseSharedMenuNumber(p, msg, agent, menu, n) {
			return true
		}
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedChooseNumber))
		return true
	}
	if menu.mode == "models" {
		e.setSharedModel(p, msg, menu, text)
		return true
	}
	if menu.mode == "hosts" {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedChooseNumber))
		return true
	}
	if menu.mode == "chats" && menu.query.WorkDir != "" && !menu.query.Archived &&
		(text == "新建" || text == "新增" || strings.EqualFold(text, "new")) {
		e.activateSharedChat(p, msg, agent, menu, SharedChat{WorkDir: menu.query.WorkDir})
		return true
	}
	if text == "" {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedChooseNumber))
		return true
	}
	query := SharedChatQuery{Keyword: text}
	if menu.mode == "chats" {
		query.WorkDir, query.Archived = menu.query.WorkDir, menu.query.Archived
	}
	e.showSharedChatPage(p, msg, agent, menu, query)
	return true
}

func (e *Engine) nextSharedMenuPage(p Platform, msg *Message, agent SharedChatAgent, menu *sharedChatMenu) {
	switch menu.mode {
	case "hosts":
		if menu.offset+sharedMenuSize < len(menu.hosts) {
			menu.offset += sharedMenuSize
			e.showSharedHosts(p, msg, menu)
			return
		}
	case "workspaces":
		if menu.offset+sharedMenuSize < len(menu.workspaces) {
			menu.offset += sharedMenuSize
			e.showSharedWorkspacePage(p, msg, menu)
			return
		}
	case "chats":
		if menu.page.Next != "" && menu.page.Next != menu.query.Cursor {
			query := menu.query
			query.Cursor = menu.page.Next
			e.showSharedChatPage(p, msg, agent, menu, query)
			return
		}
	case "models":
		if menu.offset+sharedMenuSize < len(menu.models) {
			menu.offset += sharedMenuSize
			e.showSharedModels(p, msg, menu)
			return
		}
	}
	e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedNoMore))
}

func (e *Engine) chooseSharedMenuNumber(p Platform, msg *Message, agent SharedChatAgent, menu *sharedChatMenu, n int) bool {
	switch menu.mode {
	case "hosts":
		if n <= sharedMenuSize && menu.offset+n <= len(menu.hosts) {
			menu.host = menu.hosts[menu.offset+n-1]
			target, ok := sharedChatHost(agent, menu.host.ID)
			if ok {
				e.openSharedChatMenu(p, msg, target, menu, "")
			} else {
				e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedHostUnavailable))
			}
			return true
		}
	case "home":
		commands := []string{"workspaces", "recent", "archived"}
		if n <= len(commands) {
			e.openSharedChatMenu(p, msg, agent, menu, commands[n-1])
			return true
		}
	case "workspaces":
		if n <= sharedMenuSize && menu.offset+n <= len(menu.workspaces) {
			e.showSharedChatPage(p, msg, agent, menu, SharedChatQuery{WorkDir: menu.workspaces[menu.offset+n-1]})
			return true
		}
	case "chats":
		if n <= len(menu.page.Chats) {
			e.activateSharedChat(p, msg, agent, menu, menu.page.Chats[n-1])
			return true
		}
	case "models":
		if n <= sharedMenuSize && menu.offset+n <= len(menu.models) {
			e.setSharedModel(p, msg, menu, menu.models[menu.offset+n-1].Name)
			return true
		}
	}
	return false
}

func (e *Engine) activateSharedChat(p Platform, msg *Message, agent SharedChatAgent, menu *sharedChatMenu, chat SharedChat) {
	if chat.Archived {
		menu.mode = ""
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgSharedArchived, e.sharedTitle(chat)))
		e.previewSharedChat(p, msg, agent, menu, chat, 2)
		return
	}
	dir := filepath.Clean(chat.WorkDir)
	switcher, canSwitch := e.agent.(WorkDirSwitcher)
	live, liveEnabled := liveChatAgent(agent)
	attachExisting := liveEnabled && chat.ID != ""
	if !attachExisting && (!filepath.IsAbs(dir) || (menu.host.ID == "" && !canSwitch) || !e.sharedWorkspaceAvailable(agent, dir)) {
		menu.mode = ""
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedInvalidDir))
		chat.Archived = true // History remains pageable without making this chat active.
		e.previewSharedChat(p, msg, agent, menu, chat, 2)
		return
	}
	if !filepath.IsAbs(dir) {
		dir = ""
	}
	current := e.sessions.GetOrCreateActive(msg.SessionKey)
	gen, ok := current.TryLock()
	if !ok {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedBusy))
		return
	}
	menu.mode = ""
	e.cleanupInteractiveState(msg.SessionKey)
	if menu.host.ID == "" && canSwitch && (!attachExisting || (dir != "" && e.sharedWorkspaceAvailable(agent, dir))) {
		switcher.SetWorkDir(dir)
		if e.projectState != nil {
			e.projectState.SetWorkDirOverride(dir)
			e.projectState.Save()
		}
	}
	if chat.ID == "" {
		e.sessions.newSharedChat(msg.SessionKey, "", dir, menu.host.ID)
	} else {
		e.sessions.switchToAgentSession(msg.SessionKey, chat.ID, e.agent.Name(), e.sharedTitle(chat), dir, menu.host.ID)
	}
	current.UnlockWithoutUpdate(gen)

	if chat.ID == "" {
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgSharedNewReady, filepath.Base(dir)))
		return
	}
	location := filepath.Base(dir)
	if len(menu.hosts) > 0 {
		if dir == "" {
			location = e.sharedHostLabel(menu.host)
		} else {
			location = e.sharedHostLabel(menu.host) + " / " + location
		}
	}
	menu.history = sharedHistoryView{host: menu.host.ID, thread: chat.ID}
	e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgSharedSelected, e.sharedTitle(chat), location))
	if liveEnabled {
		e.showSharedLiveStatusOnSwitch(p, msg, e.sessions.GetOrCreateActive(msg.SessionKey), live)
	}
}

func (e *Engine) sharedWorkspaceAvailable(agent SharedChatAgent, dir string) bool {
	if checker, ok := agent.(SharedChatWorkspaceChecker); ok {
		ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
		defer cancel()
		return checker.CheckSharedChatWorkspace(ctx, dir) == nil
	}
	info, err := os.Stat(dir)
	return err == nil && info.IsDir()
}

func (e *Engine) previewSharedChat(p Platform, msg *Message, agent SharedChatAgent, menu *sharedChatMenu, chat SharedChat, limit int) {
	menu.history = sharedHistoryView{host: menu.host.ID, thread: chat.ID, archived: chat.Archived}
	if chat.ID != "" && !e.commandDisabledFor(msg.UserID, "history") {
		e.showSharedHistory(p, msg, agent, &menu.history, limit)
	}
}

func (e *Engine) cmdSharedHistory(p Platform, msg *Message, args []string) bool {
	agent, ok := e.sharedWorkflow(p, msg.UserID)
	if !ok {
		return false
	}
	menu := e.sharedMenu(msg.SessionKey)
	menu.mu.Lock()
	defer menu.mu.Unlock()
	active := e.sessions.GetOrCreateActive(msg.SessionKey)
	id, host := active.GetAgentSessionID(), active.sharedChatSettings().Host
	limit := 3
	if len(args) > 0 && (strings.EqualFold(args[0], "more") || args[0] == "更多") {
		if menu.history.thread == "" || (!menu.history.archived && (menu.history.thread != id || menu.history.host != host)) ||
			(menu.history.next == "" && menu.history.remaining == "") {
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedNoMore))
			return true
		}
	} else {
		if id == "" || id == ContinueSession {
			return false
		}
		if len(args) > 0 {
			if n, err := strconv.Atoi(args[0]); err == nil && n > 0 {
				limit = min(n, 12)
			}
		}
		menu.history = sharedHistoryView{host: host, thread: id}
	}
	target, ok := sharedChatHost(agent, menu.history.host)
	if !ok {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedHostUnavailable))
		return true
	}
	e.showSharedHistory(p, msg, target, &menu.history, limit)
	return true
}

func (e *Engine) showSharedHistory(p Platform, msg *Message, agent SharedChatAgent, view *sharedHistoryView, limit int) {
	if view.remaining == "" {
		ctx, cancel := context.WithTimeout(e.ctx, 12*time.Second)
		defer cancel()
		page, err := agent.ReadSharedHistory(ctx, view.thread, view.next, limit)
		if err != nil {
			e.sharedReadError(p, msg, err)
			return
		}
		if page.Next != view.next {
			view.next = page.Next
		} else {
			view.next = ""
		}
		var text strings.Builder
		for _, item := range page.Entries {
			role := "Codex"
			if item.Role == "user" {
				role = e.i18n.T(MsgSharedYou)
			}
			fmt.Fprintf(&text, "%s\n%s\n\n", role, item.Content)
		}
		view.remaining = strings.TrimRight(text.String(), "\n")
	}
	if view.remaining == "" {
		message := e.i18n.T(MsgHistoryEmpty)
		if view.next != "" {
			message += "\n" + e.i18n.T(MsgSharedHistoryMore)
		}
		e.reply(p, msg.ReplyCtx, message)
		return
	}
	chunk, rest := sharedHistoryChunk(view.remaining)
	view.remaining = rest
	message := e.i18n.T(MsgSharedHistory) + "\n\n" + chunk
	if rest != "" || view.next != "" {
		message += "\n\n" + e.i18n.T(MsgSharedHistoryMore)
	}
	e.reply(p, msg.ReplyCtx, message)
}

// Keep a page within the personal messaging reply budget without dropping
// characters from long messages. /history more continues the same text first.
func sharedHistoryChunk(text string) (chunk, rest string) {
	const limit = 2000
	if len(text) <= limit {
		return text, ""
	}
	n := limit
	for !utf8.RuneStart(text[n]) {
		n--
	}
	return text[:n], text[n:]
}

func (e *Engine) sharedReadError(p Platform, msg *Message, err error) {
	slog.Warn("shared chat metadata read failed", "error", err)
	e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedReadFailed))
}
