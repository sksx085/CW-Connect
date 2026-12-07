package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
	"github.com/gorilla/websocket"
)

const sharedLiveReadInterval = 4 * time.Second
const sharedLiveIdleSeconds = 10 * 60

type liveDaemonSocket interface {
	SetReadDeadline(time.Time) error
	SetWriteDeadline(time.Time) error
	WriteJSON(any) error
	ReadMessage() (int, []byte, error)
}

type liveDaemonRPC struct {
	ws      liveDaemonSocket
	id      int
	capture *liveProgressCapture
	remote  *sharedSSHHost
}

type liveDaemonError struct {
	Method  string
	Code    int
	Message string
}

func (e *liveDaemonError) Error() string {
	return fmt.Sprintf("Codex daemon %s returned RPC error %d", e.Method, e.Code)
}

type liveDaemonReadError struct {
	method string
	cause  error
}

func (e *liveDaemonReadError) Error() string {
	return fmt.Sprintf("read %s from Codex daemon: %v", e.method, e.cause)
}

func (e *liveDaemonReadError) Unwrap() error { return e.cause }

func (rpc *liveDaemonRPC) call(ctx context.Context, method string, params any, result any) error {
	deadline := time.Now().Add(10 * time.Second)
	if end, ok := ctx.Deadline(); ok && end.Before(deadline) {
		deadline = end
	}
	_ = rpc.ws.SetReadDeadline(deadline)
	_ = rpc.ws.SetWriteDeadline(deadline)
	rpc.id++
	if err := rpc.ws.WriteJSON(map[string]any{"id": rpc.id, "method": method, "params": params}); err != nil {
		return fmt.Errorf("send %s to Codex daemon: %w", method, err)
	}
	for {
		var envelope struct {
			ID     int             `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		_, frame, err := rpc.ws.ReadMessage()
		if err != nil {
			return &liveDaemonReadError{method: method, cause: err}
		}
		if err := json.Unmarshal(frame, &envelope); err != nil {
			continue
		}
		// Other clients' notifications and server requests are not replies.
		if envelope.Method != "" {
			if rpc.capture != nil {
				rpc.capture.observe(envelope.Method, envelope.Params)
			}
			continue
		}
		if envelope.ID != rpc.id {
			continue
		}
		if envelope.Error != nil {
			return &liveDaemonError{Method: method, Code: envelope.Error.Code, Message: envelope.Error.Message}
		}
		if len(envelope.Result) == 0 {
			return fmt.Errorf("Codex daemon %s returned no result", method)
		}
		if result == nil {
			return nil
		}
		return json.Unmarshal(envelope.Result, result)
	}
}

func (a *Agent) SharedLiveEnabled() bool { return a.sharedLive }

func (a *Agent) sharedDaemonCommand(ctx context.Context, action ...string) (*exec.Cmd, error) {
	a.mu.RLock()
	args := append([]string(nil), a.cliExtraArgs...)
	env := append([]string(nil), a.configEnv...)
	if a.codexHome != "" {
		env = append(env, "CODEX_HOME="+a.codexHome)
	}
	cli := a.cmd
	a.mu.RUnlock()
	args = append(args, "app-server")
	return appServerProcess(ctx, a.sharedSSH, cli, "", append(args, action...), env)
}

// app-server proxy carries raw WebSocket bytes over stdio to the existing
// local control socket. Closing this connection leaves the daemon and turn running.
func (a *Agent) withSharedDaemon(ctx context.Context, use func(*liveDaemonRPC) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	args := []string{"proxy"}
	if a.sharedChatSocket != "" {
		args = append(args, "--sock", a.sharedChatSocket)
	}
	cmd, err := a.sharedDaemonCommand(ctx, args...)
	if err != nil {
		return err
	}
	socket, processIO := net.Pipe()
	defer socket.Close()
	defer processIO.Close()
	cmd.Stdin, cmd.Stdout = processIO, processIO
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start Codex daemon proxy: %w", err)
	}
	go func() {
		_ = cmd.Wait()
		_ = processIO.Close()
	}()
	stop := context.AfterFunc(ctx, func() { _ = socket.Close() })
	defer stop()
	dialer := websocket.Dialer{
		NetDialContext:   func(context.Context, string, string) (net.Conn, error) { return socket, nil },
		HandshakeTimeout: 8 * time.Second,
	}
	ws, response, err := dialer.DialContext(ctx, "ws://localhost/", nil)
	if err != nil {
		if response != nil {
			_ = response.Body.Close()
		}
		return fmt.Errorf("connect to Codex daemon: %w", err)
	}
	defer ws.Close()
	ws.SetReadLimit(24 << 20)
	rpc := &liveDaemonRPC{ws: ws, remote: a.sharedSSH}
	if err := rpc.call(ctx, "initialize", map[string]any{
		"clientInfo": map[string]string{"name": "cc-connect-weixin-live", "version": "1"},
		"capabilities": map[string]any{
			"experimentalApi": true,
			"optOutNotificationMethods": []string{
				"item/reasoning/textDelta", "item/reasoning/summaryTextDelta",
				"item/reasoning/summaryPartAdded", "item/agentMessage/delta",
				"item/commandExecution/outputDelta", "item/fileChange/outputDelta",
			},
		},
	}, nil); err != nil {
		return err
	}
	if err := ws.WriteJSON(map[string]any{"method": "initialized", "params": map[string]any{}}); err != nil {
		return err
	}
	return use(rpc)
}

type liveThread struct {
	ID     string `json:"id"`
	Cwd    string `json:"cwd"`
	Path   string `json:"path"`
	Status struct {
		Type  string   `json:"type"`
		Flags []string `json:"activeFlags"`
	} `json:"status"`
}

func (rpc *liveDaemonRPC) thread(ctx context.Context, method string, params map[string]any) (liveThread, error) {
	var result struct {
		Thread liveThread `json:"thread"`
	}
	err := rpc.call(ctx, method, params, &result)
	if err == nil && (result.Thread.ID == "" || (params["threadId"] != nil && result.Thread.ID != params["threadId"])) {
		err = fmt.Errorf("Codex daemon returned a different thread")
	}
	return result.Thread, err
}

type liveItem struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Phase    string `json:"phase"`
	Text     string `json:"text"`
	ClientID string `json:"clientId"`
}

type liveTurn struct {
	ID          string     `json:"id"`
	Status      string     `json:"status"`
	StartedAt   *int64     `json:"startedAt"`
	CompletedAt *int64     `json:"completedAt"`
	Items       []liveItem `json:"items"`
}

func (turn liveTurn) hasUnfinishedHistory() bool {
	return turn.Status == "interrupted" && turn.StartedAt != nil && turn.CompletedAt == nil
}

type liveProgressCapture struct {
	threadID     string
	turnID       string
	items        []liveItem
	historyTurn  string
	history      []liveItem
	historyIndex map[string]int
}

func (item liveItem) hasPublicProgress() bool {
	switch item.Type {
	case "agentMessage":
		return item.Phase == "commentary" && strings.TrimSpace(item.Text) != ""
	case "commandExecution", "fileChange", "webSearch", "mcpToolCall", "dynamicToolCall",
		"collabAgentToolCall", "imageGeneration", "imageView":
		return true
	default:
		return false
	}
}

func (c *liveProgressCapture) rememberHistory(turnID string, items []liveItem) {
	if c.historyTurn != turnID || c.historyIndex == nil {
		c.historyTurn, c.history = turnID, nil
		c.historyIndex = make(map[string]int)
	}
	for _, item := range items {
		if item.ID == "" || !item.hasPublicProgress() {
			continue
		}
		if index, seen := c.historyIndex[item.ID]; seen {
			c.history[index] = item
		} else {
			c.historyIndex[item.ID] = len(c.history)
			c.history = append(c.history, item)
		}
	}
}

func (c *liveProgressCapture) observe(method string, raw json.RawMessage) {
	switch method {
	case "turn/started":
		var event turnNotification
		if json.Unmarshal(raw, &event) == nil && event.ThreadID == c.threadID && event.Turn.ID != "" {
			c.turnID, c.items = event.Turn.ID, nil
		}
	case "item/started", "item/completed":
		var event struct {
			ThreadID string   `json:"threadId"`
			TurnID   string   `json:"turnId"`
			Item     liveItem `json:"item"`
		}
		if json.Unmarshal(raw, &event) != nil || event.ThreadID != c.threadID || event.TurnID == "" {
			return
		}
		if !event.Item.hasPublicProgress() || (event.Item.Type == "agentMessage" && method != "item/completed") {
			return
		}
		if c.turnID != event.TurnID {
			c.turnID, c.items = event.TurnID, nil
		}
		c.items = append(c.items, event.Item)
	}
}

func summarizeLiveItems(stored, observed []liveItem) core.SharedLiveProgress {
	var progress core.SharedLiveProgress
	seen := make(map[string]bool)
	updated := make(map[string]bool, len(observed))
	for _, item := range observed {
		if item.ID != "" {
			updated[item.ID] = true
		}
	}
	for source, items := range [][]liveItem{stored, observed} {
		for _, item := range items {
			if item.ID != "" {
				if seen[item.ID] || (source == 0 && updated[item.ID]) {
					continue
				}
				seen[item.ID] = true
			}
			// Keep only actions and public commentary. Raw reasoning, command
			// text, file contents and tool outputs do not enter this summary.
			switch item.Type {
			case "commandExecution":
				progress.Commands++
			case "fileChange":
				progress.Edits++
			case "webSearch":
				progress.Searches++
			case "mcpToolCall", "dynamicToolCall", "collabAgentToolCall", "imageGeneration", "imageView":
				progress.ExternalTools++
			case "agentMessage":
				if item.Phase == "commentary" && strings.TrimSpace(item.Text) != "" {
					note := []rune(strings.TrimSpace(item.Text))
					progress.Note = string(note[:min(len(note), 200)])
				}
			}
		}
	}
	return progress
}

type liveQueuedSubmission struct {
	ID       string `json:"id"`
	ClientID string `json:"clientUserMessageId"`
}

func (rpc *liveDaemonRPC) queue(ctx context.Context, threadID string) ([]liveQueuedSubmission, error) {
	var result struct {
		Data []liveQueuedSubmission `json:"data"`
	}
	err := rpc.call(ctx, "thread/queue/list", map[string]any{"threadId": threadID, "limit": 100}, &result)
	return result.Data, err
}

func (rpc *liveDaemonRPC) turns(ctx context.Context, threadID, view string, limit int) ([]liveTurn, error) {
	var result struct {
		Data []liveTurn `json:"data"`
	}
	err := rpc.call(ctx, "thread/turns/list", map[string]any{
		"threadId": threadID, "limit": limit, "sortDirection": "desc", "itemsView": view,
	}, &result)
	return result.Data, err
}

func (rpc *liveDaemonRPC) snapshot(ctx context.Context, threadID string) (core.SharedLiveSnapshot, error) {
	thread, err := rpc.thread(ctx, "thread/read", map[string]any{"threadId": threadID})
	if err != nil {
		return core.SharedLiveSnapshot{}, err
	}
	turns, err := rpc.turns(ctx, threadID, "notLoaded", 12)
	if err != nil {
		return core.SharedLiveSnapshot{}, err
	}
	queue, err := rpc.queue(ctx, threadID)
	if err != nil {
		return core.SharedLiveSnapshot{}, err
	}
	capture := rpc.capture
	if len(turns) > 0 {
		current := &turns[0]
		// A different server's unfinished turn can appear interrupted in a
		// disk reconstruction. Keep its liveness unverified and read its
		// recorded public activity without attempting to acquire the thread.
		if thread.Status.Type == "notLoaded" && (current.Status == "inProgress" || current.hasUnfinishedHistory()) {
			current.Status = "unverified"
		}
		if capture != nil && current.ID != "" &&
			(current.Status == "unverified" || (current.Status == "inProgress" && capture.historyTurn != current.ID)) {
			items, _, err := rpc.liveItemsPage(ctx, threadID, current.ID, "")
			if err != nil {
				slog.Debug("read recorded Codex turn activity", "error", err)
			} else {
				slices.Reverse(items)
				capture.rememberHistory(current.ID, items)
			}
		}
	}
	status := core.SharedLiveSnapshot{Status: thread.Status.Type, WaitingFor: thread.Status.Flags, Pending: len(queue)}
	for _, turn := range turns {
		var stored, observed []liveItem
		if capture != nil {
			if capture.historyTurn == turn.ID {
				stored = capture.history
			}
			if capture.turnID == turn.ID {
				observed = capture.items
			}
		}
		var startedAt time.Time
		if turn.StartedAt != nil && *turn.StartedAt > 0 {
			startedAt = time.Unix(*turn.StartedAt, 0)
		}
		status.RecentTurns = append(status.RecentTurns, core.SharedLiveTurn{
			ID: turn.ID, Status: turn.Status, StartedAt: startedAt, Progress: summarizeLiveItems(stored, observed),
		})
	}
	return status, nil
}

func (a *Agent) ReadSharedLive(ctx context.Context, threadID string) (core.SharedLiveSnapshot, error) {
	return a.readSharedLive(ctx, threadID, a.sharedLiveRecovery())
}

func (a *Agent) WatchSharedLive(ctx context.Context, threadID string, update func(core.SharedLiveSnapshot) bool) error {
	return a.withSharedDaemon(ctx, func(rpc *liveDaemonRPC) error {
		ticker := time.NewTicker(sharedLiveReadInterval)
		defer ticker.Stop()
		return a.watchSharedLive(ctx, rpc, threadID, ticker.C, update)
	})
}

func (a *Agent) watchSharedLive(ctx context.Context, rpc *liveDaemonRPC, threadID string, polls <-chan time.Time, update func(core.SharedLiveSnapshot) bool) error {
	rpc.capture = &liveProgressCapture{threadID: threadID}
	subscribed := false
	for {
		snapshot, err := rpc.snapshot(ctx, threadID)
		if err != nil {
			return err
		}
		switch {
		case snapshot.Status == "notLoaded":
			subscribed = false
		case snapshot.Status == "active" && !subscribed:
			// Public progress events may arrive before they reach stored history.
			err := a.withSharedDaemonWrite(func() error {
				_, err := rpc.thread(ctx, "thread/resume", map[string]any{"threadId": threadID, "excludeTurns": true})
				return err
			})
			if err != nil {
				return err
			}
			subscribed = true
			rpc.capture.historyTurn = ""
		case snapshot.Status != "active" && subscribed:
			// An idle subscription prevents native unloading and holds the
			// thread's writer lock. Continue polling without a subscription.
			if err := rpc.call(ctx, "thread/unsubscribe", map[string]any{"threadId": threadID}, nil); err != nil {
				return err // Closing the connection also drops the subscription.
			}
			subscribed = false
		}
		if !update(snapshot) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-polls:
		}
	}
}

func (a *Agent) SubmitSharedLive(ctx context.Context, threadID string, settings core.SharedChatSettings, input core.SharedLiveInput) (core.SharedLiveSubmission, error) {
	return a.submitSharedLive(ctx, threadID, settings, input, a.sharedLiveRecovery())
}

func (a *Agent) queueSharedLive(ctx context.Context, rpc *liveDaemonRPC, threadID string, settings core.SharedChatSettings, input core.SharedLiveInput) (core.SharedLiveSubmission, error) {
	result := core.SharedLiveSubmission{ThreadID: threadID, Position: -1}
	thread, err := a.loadSharedLiveThread(ctx, rpc, threadID, settings)
	if err != nil && !errors.Is(err, core.ErrSharedLiveOtherWriter) {
		return result, err
	}
	result.OtherWriter = errors.Is(err, core.ErrSharedLiveOtherWriter)
	result.ThreadID = thread.ID
	if settings.Permission != "" {
		if result.OtherWriter {
			return result, err
		}
		if err := rpc.setPermission(ctx, thread.ID, settings.Permission); err != nil {
			return result, err
		}
	}
	params, err := rpc.inputParams(ctx, thread, input)
	if err != nil {
		return result, err
	}
	// The native queue is shared across App Servers on the same store. Only
	// the server that loaded the thread can change its runtime settings.
	if !result.OtherWriter {
		if err := rpc.setPreferences(ctx, thread.ID, settings, settings.Model != "", settings.ReasoningEffort != ""); err != nil {
			return result, err
		}
	}
	var queued struct {
		Submission liveQueuedSubmission `json:"queuedSubmission"`
	}
	if err := rpc.call(ctx, "thread/queue/add", params, &queued); err != nil {
		return result, err
	}
	if queued.Submission.ID == "" || queued.Submission.ClientID != input.ID {
		return result, fmt.Errorf("Codex daemon did not confirm the queued message")
	}
	if list, err := rpc.queue(ctx, thread.ID); err == nil {
		result.Position = 0
		for i, item := range list {
			if item.ID == queued.Submission.ID {
				result.Position = i + 1
				break
			}
		}
	}
	return result, nil
}

func (a *Agent) loadSharedLiveThread(ctx context.Context, rpc *liveDaemonRPC, threadID string, settings core.SharedChatSettings) (liveThread, error) {
	permissionMode, err := sharedPermissionSandbox(settings.Permission)
	if err != nil {
		return liveThread{}, err
	}
	if threadID == "" {
		dir := settings.WorkDir
		if dir == "" {
			dir = a.GetWorkDir()
		}
		if a.sharedSSH == nil && !filepath.IsAbs(dir) {
			absolute, err := filepath.Abs(dir)
			if err != nil {
				return liveThread{}, err
			}
			dir = absolute
		}
		if dir == "" {
			return liveThread{}, fmt.Errorf("select a Codex workspace before starting a remote chat")
		}
		a.mu.RLock()
		mode, profile := a.mode, a.permissionProfile
		a.mu.RUnlock()
		params := map[string]any{
			"cwd": dir, "ephemeral": false,
			"config": map[string]any{"thread_unload_delay_secs": sharedLiveIdleSeconds},
		}
		if permissionMode != "" {
			params["approvalPolicy"] = "never"
			params["sandbox"] = permissionMode
		} else if approval, sandbox := appServerModeSettings(mode); approval != "" {
			params["approvalPolicy"] = approval
			if profile != "" {
				params["permissions"] = profile
			} else if sandbox != "" {
				params["sandbox"] = sandbox
			}
		}
		return rpc.thread(ctx, "thread/start", params)
	}
	thread, err := rpc.thread(ctx, "thread/read", map[string]any{"threadId": threadID})
	if err != nil {
		return liveThread{}, err
	}
	if a.cachedSharedOtherWriter(threadID, thread.Status.Type == "notLoaded" && settings.Permission == "") {
		return thread, core.ErrSharedLiveOtherWriter
	}
	if thread.Status.Type != "notLoaded" {
		return thread, nil
	}
	// Resuming can dispatch work already in the native queue. Apply an
	// explicit permission choice as part of loading the chat.
	params := map[string]any{
		"threadId": threadID, "excludeTurns": true,
		"config": map[string]any{"thread_unload_delay_secs": sharedLiveIdleSeconds},
	}
	if permissionMode != "" {
		params["approvalPolicy"] = "never"
		params["sandbox"] = permissionMode
	}
	loaded, err := rpc.thread(ctx, "thread/resume", params)
	if err != nil {
		var daemonErr *liveDaemonError
		if errors.As(err, &daemonErr) && daemonErr.Code == -32600 &&
			strings.Contains(strings.ToLower(daemonErr.Message), "already has an active writer") {
			a.rememberSharedOtherWriter(threadID)
			return thread, fmt.Errorf("%w: %w", core.ErrSharedLiveOtherWriter, err)
		}
		return liveThread{}, err
	}
	if thread.Cwd != "" && !sameCodexPath(thread.Cwd, loaded.Cwd) {
		return liveThread{}, fmt.Errorf("Codex daemon resumed in a different workspace")
	}
	return loaded, nil
}

const sharedOtherWriterTTL = 2 * time.Minute

func (a *Agent) cachedSharedOtherWriter(threadID string, canSkipResume bool) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if canSkipResume && time.Now().Before(a.otherWriterUntil[threadID]) {
		return true
	}
	delete(a.otherWriterUntil, threadID)
	return false
}

func (a *Agent) rememberSharedOtherWriter(threadID string) {
	now := time.Now()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.otherWriterUntil == nil {
		a.otherWriterUntil = make(map[string]time.Time)
	}
	for id, until := range a.otherWriterUntil {
		if !now.Before(until) {
			delete(a.otherWriterUntil, id)
		}
	}
	a.otherWriterUntil[threadID] = now.Add(sharedOtherWriterTTL)
}

func sharedPermissionSandbox(permission core.SharedChatPermission) (string, error) {
	switch permission {
	case "":
		return "", nil
	case core.SharedChatPermissionWorkspace:
		return "workspace-write", nil
	case core.SharedChatPermissionReadOnly:
		return "read-only", nil
	default:
		return "", fmt.Errorf("unknown shared chat permission")
	}
}

func (a *Agent) SetSharedLivePermission(ctx context.Context, threadID string, permission core.SharedChatPermission) error {
	return a.withSharedDaemonWrite(func() error {
		a.cachedSharedOtherWriter(threadID, false)
		return a.withSharedDaemon(ctx, func(rpc *liveDaemonRPC) error {
			thread, err := rpc.thread(ctx, "thread/read", map[string]any{"threadId": threadID})
			if err != nil {
				return err
			}
			if thread.Status.Type == "notLoaded" {
				return core.ErrSharedLivePermissionDeferred
			}
			return rpc.setPermission(ctx, thread.ID, permission)
		})
	})
}

func (rpc *liveDaemonRPC) setPermission(ctx context.Context, threadID string, permission core.SharedChatPermission) error {
	switch permission {
	case core.SharedChatPermissionWorkspace:
		return rpc.call(ctx, "thread/settings/update", map[string]any{
			"threadId": threadID, "approvalPolicy": "never",
			"sandboxPolicy": map[string]any{
				"type": "workspaceWrite", "writableRoots": []string{}, "networkAccess": false,
				"excludeSlashTmp": false, "excludeTmpdirEnvVar": false,
			},
		}, nil)
	case core.SharedChatPermissionReadOnly:
		return rpc.call(ctx, "thread/settings/update", map[string]any{
			"threadId": threadID, "approvalPolicy": "never",
			"sandboxPolicy": map[string]any{"type": "readOnly", "networkAccess": false},
		}, nil)
	default:
		return fmt.Errorf("unknown shared chat permission")
	}
}

func (rpc *liveDaemonRPC) inputParams(ctx context.Context, thread liveThread, message core.SharedLiveInput) (map[string]any, error) {
	if rpc.remote == nil && len(message.Images)+len(message.Files) > 0 {
		info, err := os.Stat(thread.Cwd)
		if !filepath.IsAbs(thread.Cwd) || err != nil || !info.IsDir() {
			return nil, core.ErrSharedAttachmentUpload
		}
	}
	text, imagePaths, err := prepareAppServerAttachments(ctx, rpc.remote, thread.Cwd, message.Text, message.ID, message.Images, message.Files)
	if err != nil {
		return nil, err
	}
	input := []map[string]any{{"type": "text", "text": text, "text_elements": []any{}}}
	for _, image := range imagePaths {
		input = append(input, map[string]any{"type": "localImage", "path": image})
	}
	return map[string]any{"threadId": thread.ID, "clientUserMessageId": message.ID, "input": input}, nil
}

func (rpc *liveDaemonRPC) insert(ctx context.Context, threadID string, input core.SharedLiveInput) error {
	thread, err := rpc.thread(ctx, "thread/read", map[string]any{"threadId": threadID})
	if err != nil {
		return err
	}
	if thread.Status.Type != "active" && thread.Status.Type != "notLoaded" {
		return core.ErrSharedLiveNoActiveTurn
	}
	turns, err := rpc.turns(ctx, threadID, "notLoaded", 1)
	if err != nil {
		return err
	}
	if thread.Status.Type == "notLoaded" {
		// The saved activity can indicate a turn held by another server.
		// Loading the thread here could start queued work.
		if len(turns) > 0 && (turns[0].Status == "inProgress" || turns[0].hasUnfinishedHistory()) {
			return core.ErrSharedLiveTurnUnavailable
		}
		return core.ErrSharedLiveNoActiveTurn
	}
	if len(turns) == 0 || turns[0].ID == "" || turns[0].Status != "inProgress" {
		return core.ErrSharedLiveNoActiveTurn
	}
	params, err := rpc.inputParams(ctx, thread, input)
	if err != nil {
		return err
	}
	params["expectedTurnId"] = turns[0].ID
	var inserted struct {
		TurnID string `json:"turnId"`
	}
	if err := rpc.call(ctx, "turn/steer", params, &inserted); err != nil {
		var rpcErr *liveDaemonError
		if errors.As(err, &rpcErr) {
			text := strings.ToLower(rpcErr.Message)
			if strings.Contains(text, "no active turn") || strings.Contains(text, "turn id mismatch") ||
				strings.Contains(text, "expected turn id") || strings.Contains(text, "expectedturnid") {
				return core.ErrSharedLiveNoActiveTurn
			}
		}
		return err
	}
	if inserted.TurnID != turns[0].ID {
		return fmt.Errorf("Codex daemon did not confirm the active turn")
	}
	return nil
}

func (a *Agent) SetSharedLivePreferences(ctx context.Context, threadID string, settings core.SharedChatSettings, model, effort bool) error {
	return a.withSharedDaemonWrite(func() error {
		return a.withSharedDaemon(ctx, func(rpc *liveDaemonRPC) error {
			if _, err := a.loadSharedLiveThread(ctx, rpc, threadID, settings); err != nil {
				return err
			}
			return rpc.setPreferences(ctx, threadID, settings, model, effort)
		})
	})
}

func (rpc *liveDaemonRPC) setPreferences(ctx context.Context, threadID string, settings core.SharedChatSettings, model, effort bool) error {
	if !model && !effort {
		return nil
	}
	params := map[string]any{"threadId": threadID}
	if model {
		value := settings.Model
		if value == "" {
			var configuration struct {
				Config struct {
					Model string `json:"model"`
				} `json:"config"`
			}
			read := map[string]any{"includeLayers": false}
			if settings.WorkDir != "" {
				read["cwd"] = settings.WorkDir
			}
			if err := rpc.call(ctx, "config/read", read, &configuration); err != nil {
				return err
			}
			value = configuration.Config.Model
			if value == "" {
				var catalog struct {
					Data []nativeModel `json:"data"`
				}
				if err := rpc.call(ctx, "model/list", map[string]any{"limit": 50}, &catalog); err != nil {
					return err
				}
				for _, candidate := range catalog.Data {
					if candidate.IsDefault {
						value = candidate.Model
						break
					}
				}
			}
			if value == "" {
				return fmt.Errorf("Codex daemon did not report a default model")
			}
		}
		params["model"] = value
	}
	if effort {
		if settings.ReasoningEffort == "" {
			params["effort"] = nil
		} else {
			params["effort"] = settings.ReasoningEffort
		}
	}
	return rpc.call(ctx, "thread/settings/update", params, nil)
}
