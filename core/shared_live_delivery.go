package core

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type sharedLiveCheckpoint struct {
	Platform  string                 `json:"platform"`
	UserID    string                 `json:"user_id"`
	SessionID string                 `json:"session_id"`
	Peer      string                 `json:"peer"`
	Host      string                 `json:"host,omitempty"`
	Thread    string                 `json:"thread"`
	Seen      []string               `json:"seen_turn_ids"`
	Pending   []sharedLiveCompletion `json:"pending,omitempty"`
}

type sharedLiveCompletion struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

func enqueueSharedLiveCompletions(pending []sharedLiveCompletion, snapshot SharedLiveSnapshot, seen map[string]bool) []sharedLiveCompletion {
	queued := make(map[string]bool, len(pending))
	for _, completion := range pending {
		queued[completion.ID] = true
	}
	for i := len(snapshot.RecentTurns) - 1; i >= 0; i-- {
		turn := snapshot.RecentTurns[i]
		if turn.ID != "" && endedSharedLiveTurn(turn.Status) != "" && !seen[turn.ID] && !queued[turn.ID] {
			pending = append(pending, sharedLiveCompletion{ID: turn.ID, Status: turn.Status})
			queued[turn.ID] = true
		}
	}
	return pending
}

func (e *Engine) sharedLiveCheckpointDir() string {
	if store := e.sessions.StorePath(); store != "" {
		return store + ".live"
	}
	return ""
}

func (e *Engine) sharedLiveCheckpointPath(key sharedLiveWatchKey) string {
	if dir := e.sharedLiveCheckpointDir(); dir != "" {
		sum := sha256.Sum256([]byte(key.peer + "\x00" + key.host + "\x00" + key.thread))
		return filepath.Join(dir, fmt.Sprintf("%x.json", sum))
	}
	return ""
}

func readSharedLiveCheckpoint(path string) (*sharedLiveCheckpoint, error) {
	payload, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var saved sharedLiveCheckpoint
	if err := json.Unmarshal(payload, &saved); err != nil {
		return nil, err
	}
	if saved.Seen == nil {
		return nil, errors.New("saved Codex watch is missing its delivery baseline")
	}
	for _, pending := range saved.Pending {
		if pending.ID == "" || endedSharedLiveTurn(pending.Status) == "" {
			return nil, errors.New("saved Codex watch includes an invalid pending reply")
		}
	}
	return &saved, nil
}

func (e *Engine) loadSharedLiveCheckpoint(w *sharedLiveWatch) *sharedLiveCheckpoint {
	path := e.sharedLiveCheckpointPath(w.key)
	if path == "" {
		return nil
	}
	saved, err := readSharedLiveCheckpoint(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("load shared Codex delivery checkpoint", "project", e.name, "error", err)
		}
		return nil
	}
	if saved.Platform != w.platform.Name() || saved.UserID != w.userID || saved.SessionID != w.sessionID ||
		saved.Peer != w.key.peer || saved.Host != w.key.host || saved.Thread != w.key.thread {
		return nil
	}
	return saved
}

func (e *Engine) saveSharedLiveCheckpoint(w *sharedLiveWatch, seen map[string]bool, pending []sharedLiveCompletion) {
	path := e.sharedLiveCheckpointPath(w.key)
	if path == "" {
		return
	}
	saved := sharedLiveCheckpoint{
		Platform: w.platform.Name(), UserID: w.userID, SessionID: w.sessionID,
		Peer: w.key.peer, Host: w.key.host, Thread: w.key.thread,
		Seen: make([]string, 0, len(seen)), Pending: pending,
	}
	// A pending turn can be delivered after it leaves the recent window.
	// Keep its confirmation even if a later snapshot omits it.
	for id := range seen {
		saved.Seen = append(saved.Seen, id)
	}
	slices.Sort(saved.Seen)
	err := os.MkdirAll(filepath.Dir(path), 0o700)
	if err == nil {
		var data []byte
		data, err = json.Marshal(saved)
		if err == nil {
			err = AtomicWriteFile(path, data, 0o600)
		}
	}
	if err != nil {
		slog.Warn("persist shared Codex delivery checkpoint", "project", e.name, "error", err)
	}
}

func (e *Engine) removeSharedLiveCheckpoint(w *sharedLiveWatch) {
	if path := e.sharedLiveCheckpointPath(w.key); path != "" {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			slog.Warn("remove shared Codex delivery checkpoint", "project", e.name, "error", err)
		}
	}
}

func (e *Engine) resumeSharedLiveWatches(p Platform) {
	restore, ok := p.(SharedLiveReplyContextRestorer)
	if !ok {
		return
	}
	dir := e.sharedLiveCheckpointDir()
	if dir == "" {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("list shared Codex delivery checkpoints", "project", e.name, "error", err)
		}
		return
	}
	owners, _ := e.sessions.SessionKeyMap()
	for _, entry := range entries {
		if e.ctx.Err() != nil {
			return
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		saved, err := readSharedLiveCheckpoint(path)
		if err != nil {
			slog.Debug("read saved Codex watch", "project", e.name, "error", err)
			continue
		}
		if saved.Platform != p.Name() || saved.Peer == "" || owners[saved.SessionID] != saved.Peer ||
			path != e.sharedLiveCheckpointPath(sharedLiveWatchKey{peer: saved.Peer, host: saved.Host, thread: saved.Thread}) {
			continue
		}
		current := e.sessions.FindByID(saved.SessionID)
		if current == nil || current.GetAgentSessionID() != saved.Thread || current.sharedChatSettings().Host != saved.Host {
			continue
		}
		root, allowed := e.sharedWorkflow(p, saved.UserID)
		if !allowed {
			continue
		}
		target, _ := sharedChatHost(root, saved.Host)
		agent, live := liveChatAgent(target)
		if !live {
			continue
		}
		replyCtx, err := restore.RestoreSharedLiveReplyCtx(saved.Peer, saved.UserID)
		if err != nil {
			slog.Debug("restore shared Codex reply route", "project", e.name, "error", err)
			continue
		}
		msg := &Message{SessionKey: saved.Peer, UserID: saved.UserID, ReplyCtx: replyCtx}
		e.ensureSharedLiveWatch(p, msg, current, agent, nil)
	}
}
