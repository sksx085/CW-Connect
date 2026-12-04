package core

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	bugLogBytes   = 512 << 10
	bugEventLimit = 200
	bugLogWindow  = 2 * time.Hour
)

// BugLog reads the daemon log or keeps a bounded tail of foreground output.
type BugLog struct {
	path    string
	mu      sync.Mutex
	tail    []byte
	clipped bool
}

func NewBugLog(path string) *BugLog {
	return &BugLog{path: path}
}

func (log *BugLog) Write(p []byte) (int, error) {
	log.mu.Lock()
	defer log.mu.Unlock()
	size := len(p)
	if size >= bugLogBytes {
		log.tail = append(log.tail[:0], p[size-bugLogBytes:]...)
		log.clipped = true
		return size, nil
	}
	if discard := len(log.tail) + size - bugLogBytes; discard > 0 {
		log.tail = log.tail[:copy(log.tail, log.tail[discard:])]
		log.clipped = true
	}
	log.tail = append(log.tail, p...)
	return size, nil
}

func (log *BugLog) snapshot() ([]byte, error) {
	if log == nil {
		return nil, errors.New("no log source configured")
	}
	if log.path == "" {
		log.mu.Lock()
		defer log.mu.Unlock()
		return bytes.Clone(dropPartialBugLogLine(log.tail, log.clipped)), nil
	}
	st, err := os.Stat(log.path)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, errors.New("log source is not a regular file")
	}
	f, err := os.Open(log.path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	offset := max(int64(0), st.Size()-bugLogBytes)
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil, err
	}
	b, err := io.ReadAll(io.LimitReader(f, bugLogBytes))
	return dropPartialBugLogLine(b, offset > 0), err
}

func dropPartialBugLogLine(data []byte, clipped bool) []byte {
	if !clipped {
		return data
	}
	_, rest, _ := bytes.Cut(data, []byte("\n"))
	return rest
}

type bugEvent struct {
	Time      time.Time `json:"time"`
	Level     string    `json:"level"`
	Event     string    `json:"event"`
	Command   string    `json:"command,omitempty"`
	Operation string    `json:"operation,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	RPCMethod string    `json:"rpc_method,omitempty"`
	ErrorCode *int      `json:"error_code,omitempty"`
}

// Only known messages and fields with enumerated or numeric values enter the
// bundle. The original log text can contain prompts, paths and credentials.
func parseBugEvents(data []byte, project string, now time.Time) []bugEvent {
	oldest := now.Add(-bugLogWindow)
	events := make([]bugEvent, 0)
	for _, line := range bytes.Split(data, []byte("\n")) {
		event, ok := parseBugEvent(string(line), project)
		if ok && !event.Time.Before(oldest) {
			events = append(events, event)
		}
	}
	return events[max(0, len(events)-bugEventLimit):]
}

var bugLogField = regexp.MustCompile(`(?:^|[[:space:]])([A-Za-z_][A-Za-z0-9_.-]*)=("(?:[^"\\]|\\.)*"|[^[:space:]]+)`)
var bugRPCError = regexp.MustCompile(`Codex daemon ([A-Za-z/]+) returned RPC error (-?[0-9]{1,10})\b`)
var bugCDNError = regexp.MustCompile(`CDN upload client error ([45][0-9]{2})\b`)

func parseBugEvent(line, project string) (bugEvent, bool) {
	if !strings.HasPrefix(line, "time=") {
		return bugEvent{}, false
	}
	var stamp, level, message, logProject, platform, cmd, op, reason, errorText, code string
	for _, part := range bugLogField.FindAllStringSubmatch(line, -1) {
		value := part[2]
		if strings.HasPrefix(value, `"`) {
			unquoted, err := strconv.Unquote(value)
			if err != nil {
				continue
			}
			value = unquoted
		}
		switch part[1] {
		case "time":
			stamp = value
		case "level":
			level = value
		case "msg":
			message = value
		case "project":
			logProject = value
		case "platform":
			platform = value
		case "command":
			cmd = value
		case "operation":
			op = value
		case "reason":
			reason = value
		case "error", "err":
			errorText = value
		case "errcode":
			code = value
		}
	}
	if (logProject != "" && logProject != project) || (platform != "" && platform != "weixin") {
		return bugEvent{}, false
	}
	ts, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil {
		return bugEvent{}, false
	}
	switch level {
	case "DEBUG", "INFO", "WARN", "ERROR":
	default:
		return bugEvent{}, false
	}
	event := bugEvent{Time: ts.UTC(), Level: level}
	switch message {
	case "audit: command_executed", "audit: command_blocked":
		switch cmd {
		case "switch_chat", "switch_model", "switch_reasoning", "now", "status", "history", "bug_collect":
			event.Command = cmd
		default:
			return bugEvent{}, false
		}
	case "cc-connect is running", "platform ready", "engine started with partial readiness",
		"weixin: ilink ready-for-poll", "weixin: getUpdates failed", "weixin: getUpdates ret",
		"weixin: sendMessage declined by API", "weixin: session paused after gateway error",
		"weixin: chunk send failed, message incomplete", "weixin: cannot send message - missing context_token",
		"weixin: inbound image CDN failed", "weixin: inbound file CDN failed",
		"weixin: inbound video CDN failed", "weixin: inbound voice CDN failed",
		"weixin: CDN upload request failed", "weixin: CDN upload server error", "weixin: CDN upload bad response",
		"shared chat metadata read failed", "shared reasoning catalog read failed", "set shared Codex turn preference",
		"shared Codex attachment upload failed", "shared Codex message acknowledgement failed",
		"shared Codex insert rejected", "shared Codex message accepted", "shared Codex live status connection will retry",
		"read shared Codex live status", "read finished shared Codex response",
		"failed to start interactive session", "agent error", "turn complete", "send bug report failed":
	case "":
		return bugEvent{}, false
	default:
		if level != "WARN" && level != "ERROR" {
			return bugEvent{}, false
		}
		message = "other diagnostic event"
	}
	event.Event = message
	if op == "insert" || op == "queue" {
		event.Operation = op
	}
	switch reason {
	case "disabled", "unauthorized", "no_active_turn", "turn_unavailable":
		event.Reason = reason
	}
	if parts := bugRPCError.FindStringSubmatch(errorText); len(parts) == 3 {
		switch parts[1] {
		case "initialize", "thread/read", "thread/list", "thread/resume", "thread/start",
			"thread/queue/add", "thread/queue/list", "thread/turns/list", "thread/items/list",
			"thread/settings/update", "turn/steer", "config/read", "model/list":
			event.RPCMethod, code = parts[1], parts[2]
		}
	} else if parts := bugCDNError.FindStringSubmatch(errorText); len(parts) == 2 && code == "" {
		event.Reason, code = "cdn_http_error", parts[1]
	} else if event.Reason == "" {
		lower := strings.ToLower(errorText)
		switch {
		case strings.Contains(lower, "deadline exceeded") || strings.Contains(lower, "timed out"):
			event.Reason = "timeout"
		case strings.Contains(lower, "connection refused"):
			event.Reason = "connection_refused"
		case strings.Contains(lower, "permission denied"):
			event.Reason = "permission_denied"
		}
	}
	if n, err := strconv.Atoi(code); err == nil && n >= -2147483648 && n <= 2147483647 {
		event.ErrorCode = &n
	}
	return event, true
}

type bugReportSummary struct {
	GeneratedAt  time.Time `json:"generated_at"`
	Version      string    `json:"version"`
	Commit       string    `json:"commit"`
	OS           string    `json:"os"`
	Arch         string    `json:"arch"`
	ChatSelected bool      `json:"chat_selected"`
	HostKind     string    `json:"host_kind,omitempty"`
	LogAvailable bool      `json:"log_available"`
	EventCount   int       `json:"event_count"`
	LatestIssue  *bugEvent `json:"latest_issue,omitempty"`
}

func zipBugReport(summary bugReportSummary, events []bugEvent) ([]byte, error) {
	var data bytes.Buffer
	archive := zip.NewWriter(&data)
	report, err := archive.Create("report.json")
	if err != nil {
		return nil, err
	}
	enc := json.NewEncoder(report)
	enc.SetIndent("", "  ")
	if err := enc.Encode(summary); err != nil {
		return nil, err
	}
	logs, err := archive.Create("events.jsonl")
	if err != nil {
		return nil, err
	}
	enc = json.NewEncoder(logs)
	for _, event := range events {
		if err := enc.Encode(event); err != nil {
			return nil, err
		}
	}
	if err := archive.Close(); err != nil {
		return nil, err
	}
	return data.Bytes(), nil
}

// SetBugLog supplies the process log source before the engine starts.
func (e *Engine) SetBugLog(log *BugLog) {
	e.bugLog = log
}

func (e *Engine) cmdBugCollect(p Platform, msg *Message) {
	wechat, ok := p.(SharedChatPlatform)
	if !ok || !wechat.AllowsSharedChats(msg.UserID) {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgBugCollectDenied))
		return
	}
	send, ok := p.(FileSender)
	if !ok {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgBugCollectFailed))
		return
	}

	now := time.Now().UTC()
	data, readErr := e.bugLog.snapshot()
	events := parseBugEvents(data, e.name, now)
	summary := bugReportSummary{
		GeneratedAt: now, Version: CurrentVersion, Commit: CurrentCommit, OS: runtime.GOOS, Arch: runtime.GOARCH,
		LogAvailable: readErr == nil, EventCount: len(events),
	}
	if active := e.sessions.FindByID(e.sessions.ActiveSessionID(msg.SessionKey)); active != nil {
		thread := active.GetAgentSessionID()
		summary.ChatSelected = thread != "" && thread != ContinueSession
		if summary.ChatSelected {
			summary.HostKind = "local"
			if active.sharedChatSettings().Host != "" {
				summary.HostKind = "ssh"
			}
		}
	}
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Level == "WARN" || events[i].Level == "ERROR" {
			summary.LatestIssue = &events[i]
			break
		}
	}
	archive, err := zipBugReport(summary, events)
	if err != nil {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgBugCollectFailed))
		return
	}
	name := "cw-connect-bug-" + now.Format("20060102-150405.000Z") + ".zip"
	ctx, cancel := context.WithTimeout(e.ctx, 30*time.Second)
	defer cancel()
	err = send.SendFile(ctx, msg.ReplyCtx, FileAttachment{MimeType: "application/zip", FileName: name, Data: archive})
	if err != nil {
		slog.Warn("send bug report failed", "project", e.name, "error", err)
		if e.dataDir != "" {
			dir := filepath.Join(e.dataDir, "diagnostics")
			path := filepath.Join(dir, strings.TrimSuffix(name, ".zip")+"-"+rand.Text()+".zip")
			if os.MkdirAll(dir, 0o700) == nil && AtomicWriteFile(path, archive, 0o600) == nil {
				e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgBugCollectSaved, path))
				return
			}
		}
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgBugCollectFailed))
	}
}
