package core

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	sharedLiveProgressInterval = 30 * time.Second
	sharedLiveQuietInterval    = 75 * time.Second
)

type sharedLiveFeedback struct {
	turnID   string
	sentAt   time.Time
	progress SharedLiveProgress
}

func (f *sharedLiveFeedback) next(now time.Time, turn SharedLiveTurn) MsgKey {
	if turn.ID != f.turnID {
		*f = sharedLiveFeedback{turnID: turn.ID, sentAt: now}
		return ""
	}
	silence := now.Sub(f.sentAt)
	if silence >= sharedLiveProgressInterval && turn.Progress != (SharedLiveProgress{}) && turn.Progress != f.progress {
		f.progress, f.sentAt = turn.Progress, now
		return MsgSharedLiveProgress
	}
	if silence >= sharedLiveQuietInterval {
		f.sentAt = now
		return MsgSharedLiveStillWorking
	}
	return ""
}

type sharedLiveWatchKey struct {
	peer, host, thread string
}

type sharedLiveWatch struct {
	key       sharedLiveWatchKey
	sessionID string
	title     string
	agent     SharedLiveChatAgent
	platform  Platform

	mu       sync.Mutex
	replyCtx any
	touched  time.Time
	closed   bool
}

func liveChatAgent(agent SharedChatAgent) (SharedLiveChatAgent, bool) {
	live, ok := agent.(SharedLiveChatAgent)
	return live, ok && live.SharedLiveEnabled()
}

func (e *Engine) activeSharedLive(p Platform, msg *Message) (SharedLiveChatAgent, *Session, bool) {
	root, allowed := e.sharedWorkflow(p, msg.UserID)
	if !allowed {
		return nil, nil, false
	}
	session := e.sessions.GetOrCreateActive(msg.SessionKey)
	agent, _ := sharedChatHost(root, session.sharedChatSettings().Host)
	live, enabled := liveChatAgent(agent)
	return live, session, enabled
}

func sharedInsertPrefix(text string) (string, bool) {
	for _, prefix := range []string{"插入：", "插入:"} {
		if value, ok := strings.CutPrefix(text, prefix); ok {
			return strings.TrimSpace(value), true
		}
	}
	return text, false
}

func (e *Engine) handleSharedLiveMessage(p Platform, msg *Message, content string) bool {
	agent, session, enabled := e.activeSharedLive(p, msg)
	if !enabled {
		return false
	}
	if msg.MediaUnavailable {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedMediaDownloadFailed))
		return true
	}
	text, insert := sharedInsertPrefix(content)
	// Keep the selected chat stable while staging attachments and submitting
	// the message. The turn runs independently of this lock.
	menu := e.sharedMenu(msg.SessionKey)
	menu.mu.Lock()
	defer menu.mu.Unlock()
	agent, session, enabled = e.activeSharedLive(p, msg)
	if !enabled {
		return false
	}
	pending, handled := e.prepareSharedPendingMedia(p, msg, menu, session, text, insert)
	if handled {
		return true
	}
	images, files := msg.Images, msg.Files
	if pending != nil {
		images = append(slices.Clone(pending.Images), images...)
		files = append(slices.Clone(pending.Files), files...)
	}
	hasAttachments := len(images)+len(files) > 0
	if insert && text == "" && !hasAttachments {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedLiveInsertUsage))
		return true
	}
	settings := session.sharedChatSettings()
	threadID := session.GetAgentSessionID()
	if threadID == ContinueSession {
		threadID = ""
	}
	timeout := 22 * time.Second
	if hasAttachments {
		timeout = 2 * time.Minute
	}
	ctx, cancel := context.WithTimeout(e.ctx, timeout)
	defer cancel()
	if threadID != "" {
		key := sharedLiveWatchKey{peer: msg.SessionKey, host: settings.Host, thread: threadID}
		var baseline *SharedLiveSnapshot
		if _, watching := e.sharedLiveWatches.Load(key); !watching {
			snapshot, err := agent.ReadSharedLive(ctx, threadID)
			if err == nil {
				baseline = &snapshot
			}
		}
		e.ensureSharedLiveWatch(p, msg, session, agent, baseline)
	}
	messageID := msg.MessageID
	if messageID == "" {
		messageID = fmt.Sprint(time.Now().UnixNano())
	}
	operation := "queue"
	if insert {
		operation = "insert"
	}
	digest := sha256.Sum256([]byte(e.name + "\x00" + msg.SessionKey + "\x00" + messageID))
	submitted, err := agent.SubmitSharedLive(ctx, threadID, settings, SharedLiveInput{
		ID: fmt.Sprintf("weixin-%x", digest[:16]), Text: text, Insert: insert,
		Images: images, Files: files,
	})
	if threadID == "" && submitted.ThreadID != "" {
		session.SetAgentSessionID(submitted.ThreadID, e.agent.Name())
		e.sessions.Save()
		e.ensureSharedLiveWatch(p, msg, session, agent, &SharedLiveSnapshot{})
	}
	if err != nil {
		switch {
		case errors.Is(err, ErrSharedLiveNoActiveTurn):
			slog.Info("shared Codex insert rejected", "project", e.name, "operation", operation, "reason", "no_active_turn")
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedLiveNoTurn))
		case errors.Is(err, ErrSharedLiveTurnUnavailable):
			slog.Warn("shared Codex insert rejected", "project", e.name, "operation", operation, "reason", "turn_unavailable")
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedLiveTurnUnavailable))
		case errors.Is(err, ErrSharedAttachmentUpload):
			slog.Warn("shared Codex attachment upload failed", "project", e.name, "operation", operation, "error", err)
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedAttachmentUploadFailed))
		case errors.Is(err, ErrSharedLiveOtherWriter):
			slog.Info("shared Codex submission is waiting for its configured permissions", "project", e.name)
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedPermissionOtherWriter))
		default:
			slog.Warn("shared Codex message acknowledgement failed", "project", e.name, "operation", operation, "error", err)
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedLiveUnconfirmed))
		}
		return true
	}
	if pending != nil {
		if err := e.saveSharedPendingMedia(menu, msg.SessionKey, session.ID, nil); err != nil {
			slog.Warn("clear submitted chat images", "project", e.name, "error", err)
		}
	}
	msg.Content = text
	slog.Info("shared Codex message accepted", "project", e.name, "operation", operation)
	runMessageAccepted(msg)
	session.TouchUserActivity()
	e.sessions.Save()
	var reply string
	switch {
	case insert:
		reply = e.i18n.T(MsgSharedLiveInserted)
	case submitted.Position > 0:
		reply = e.i18n.Tf(MsgSharedLiveQueued, submitted.Position)
	case submitted.Position == 0:
		reply = e.i18n.T(MsgSharedLiveSubmitted)
	default:
		reply = e.i18n.T(MsgSharedLiveAccepted)
	}
	if submitted.OtherWriter {
		reply += "\n" + e.i18n.T(MsgSharedLiveOtherWriterQueue)
	}
	e.reply(p, msg.ReplyCtx, reply)
	return true
}

func (e *Engine) showSharedLiveStatus(p Platform, msg *Message, session *Session, agent SharedLiveChatAgent) {
	threadID := session.GetAgentSessionID()
	if threadID == "" || threadID == ContinueSession {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSessionNotStarted))
		return
	}
	ctx, cancel := context.WithTimeout(e.ctx, 12*time.Second)
	defer cancel()
	snapshot, err := agent.ReadSharedLive(ctx, threadID)
	if err != nil {
		slog.Warn("read shared Codex live status", "project", e.name, "error", err)
		e.ensureSharedLiveWatch(p, msg, session, agent, nil)
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedLiveUnavailable))
		return
	}
	e.ensureSharedLiveWatch(p, msg, session, agent, &snapshot)
	e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgSharedLiveStatus, e.i18n.T(sharedLiveState(snapshot)), snapshot.Pending))
}

func sharedLiveState(snapshot SharedLiveSnapshot) MsgKey {
	switch {
	case slices.Contains(snapshot.WaitingFor, "waitingOnApproval"):
		return MsgSharedLiveWaitingApproval
	case slices.Contains(snapshot.WaitingFor, "waitingOnUserInput"):
		return MsgSharedLiveWaitingInput
	case snapshot.Status == "active":
		return MsgSharedLiveRunning
	case snapshot.Status == "systemError":
		return MsgSharedLiveUnavailable
	case snapshot.Pending > 0:
		return MsgSharedLivePending
	case len(snapshot.RecentTurns) > 0 && snapshot.RecentTurns[0].Status == "unverified":
		return MsgSharedLiveUnknownTurnStatus
	case len(snapshot.RecentTurns) > 0 && snapshot.RecentTurns[0].Status != "inProgress":
		if state := endedSharedLiveTurn(snapshot.RecentTurns[0].Status); state != "" {
			return state
		}
	}
	return MsgSharedLiveIdle
}

func endedSharedLiveTurn(status string) MsgKey {
	switch status {
	case "completed":
		return MsgSharedLiveCompleted
	case "failed", "systemError":
		return MsgSharedLiveFailed
	case "interrupted", "cancelled":
		return MsgSharedLiveInterrupted
	default:
		return ""
	}
}

func (e *Engine) ensureSharedLiveWatch(p Platform, msg *Message, session *Session, agent SharedLiveChatAgent, initial *SharedLiveSnapshot) {
	key := sharedLiveWatchKey{peer: msg.SessionKey, host: session.sharedChatSettings().Host, thread: session.GetAgentSessionID()}
	if key.thread == "" || key.thread == ContinueSession {
		return
	}
	for {
		candidate := &sharedLiveWatch{
			key: key, sessionID: session.ID, title: sharedOneLine(session.GetName(), 45), agent: agent,
			platform: p, replyCtx: msg.ReplyCtx, touched: time.Now(),
		}
		existing, loaded := e.sharedLiveWatches.LoadOrStore(key, candidate)
		if !loaded {
			go e.watchSharedLive(candidate, initial)
			return
		}
		watch := existing.(*sharedLiveWatch)
		watch.mu.Lock()
		closed := watch.closed
		if !closed {
			watch.replyCtx, watch.touched = msg.ReplyCtx, time.Now()
		}
		watch.mu.Unlock()
		if !closed {
			return
		}
		e.sharedLiveWatches.CompareAndDelete(key, watch)
	}
}

func (e *Engine) watchSharedLive(w *sharedLiveWatch, initial *SharedLiveSnapshot) {
	defer e.sharedLiveWatches.CompareAndDelete(w.key, w)
	seen := make(map[string]bool)
	baseline := func(snapshot SharedLiveSnapshot) {
		for _, turn := range snapshot.RecentTurns {
			if endedSharedLiveTurn(turn.Status) != "" {
				seen[turn.ID] = true
			}
		}
	}
	var lastState MsgKey
	if initial != nil {
		baseline(*initial)
		lastState = sharedLiveState(*initial)
	}
	var feedback sharedLiveFeedback
	hadSnapshot := initial != nil
	retryDelay := 4 * time.Second
	for e.ctx.Err() == nil {
		err := w.agent.WatchSharedLive(e.ctx, w.key.thread, func(snapshot SharedLiveSnapshot) bool {
			if e.ctx.Err() != nil {
				return false
			}
			state := sharedLiveState(snapshot)
			if !hadSnapshot {
				baseline(snapshot)
				lastState, hadSnapshot = state, true
			}
			w.mu.Lock()
			replyCtx, touched := w.replyCtx, w.touched
			w.mu.Unlock()
			title := w.title
			if title == "" || title == "session" {
				title = e.i18n.T(MsgSharedUntitled)
			}
			// The daemon may have started the next queued turn before this
			// read; report the prior turn's own status, in chronological order.
			delivered := true
			for i := len(snapshot.RecentTurns) - 1; i >= 0; i-- {
				turn := snapshot.RecentTurns[i]
				if outcome := endedSharedLiveTurn(turn.Status); outcome != "" && turn.ID != "" && !seen[turn.ID] {
					err := e.reportSharedLiveCompletion(w, replyCtx, title, turn, outcome)
					delivered = delivered && err == nil
					seen[turn.ID] = err == nil
				}
			}
			selected := e.sessions.ActiveSessionID(w.key.peer) == w.sessionID
			if state != lastState && (state == MsgSharedLiveWaitingApproval || state == MsgSharedLiveWaitingInput ||
				(selected && state == MsgSharedLiveRunning)) {
				status := e.i18n.Tf(MsgSharedLiveStatus, e.i18n.T(state), snapshot.Pending)
				e.send(w.platform, replyCtx, e.i18n.Tf(MsgSharedLiveNotice, title, status))
			}
			lastState = state
			now := time.Now()
			if selected && state == MsgSharedLiveRunning && len(snapshot.RecentTurns) > 0 &&
				snapshot.RecentTurns[0].Status == "inProgress" && snapshot.RecentTurns[0].ID != "" {
				current := snapshot.RecentTurns[0]
				switch feedback.next(now, current) {
				case MsgSharedLiveProgress:
					e.reportSharedLiveProgress(w.platform, replyCtx, title, current.Progress)
				case MsgSharedLiveStillWorking:
					e.send(w.platform, replyCtx, e.i18n.Tf(MsgSharedLiveNotice, title, e.i18n.T(MsgSharedLiveStillWorking)))
				}
			} else {
				// Paused turns and chats the user has left don't send
				// progress reminders. Allow an interval after returning.
				feedback.sentAt = now
			}
			retryDelay = 4 * time.Second
			if !selected && delivered && snapshot.Pending == 0 && snapshot.Status != "active" && time.Since(touched) > time.Minute {
				w.mu.Lock()
				defer w.mu.Unlock()
				if e.sessions.ActiveSessionID(w.key.peer) != w.sessionID && time.Since(w.touched) > time.Minute {
					w.closed = true
					return false
				}
			}
			return true
		})
		if err == nil || e.ctx.Err() != nil {
			return
		}
		slog.Debug("shared Codex live status connection will retry", "error", err)
		timer := time.NewTimer(retryDelay)
		select {
		case <-timer.C:
		case <-e.ctx.Done():
			timer.Stop()
			return
		}
		if retryDelay < 30*time.Second {
			retryDelay *= 2
			if retryDelay > 30*time.Second {
				retryDelay = 30 * time.Second
			}
		}
	}
}

func (e *Engine) reportSharedLiveCompletion(w *sharedLiveWatch, replyCtx any, title string, turn SharedLiveTurn, outcome MsgKey) error {
	content := e.i18n.Tf(MsgSharedLiveNotice, title, e.i18n.T(outcome))
	if outcome == MsgSharedLiveCompleted {
		ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
		defer cancel()
		text, err := w.agent.SharedLiveReply(ctx, w.key.thread, turn.ID)
		if err != nil {
			slog.Warn("read finished shared Codex response", "error", err)
		} else if strings.TrimSpace(text) != "" {
			content += "\n\n" + text
		}
	}
	for _, part := range SplitMessageCodeFenceAware(content, maxPlatformMessageLen) {
		if err := e.sendWithError(w.platform, replyCtx, part); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) reportSharedLiveProgress(p Platform, replyCtx any, title string, progress SharedLiveProgress) {
	var steps []string
	for _, step := range []struct {
		count int
		label MsgKey
	}{
		{progress.Commands, MsgSharedLiveProgressCommands},
		{progress.Searches, MsgSharedLiveProgressSearches},
		{progress.Edits, MsgSharedLiveProgressEdits},
		{progress.ExternalTools, MsgSharedLiveProgressTools},
	} {
		if step.count > 0 {
			steps = append(steps, e.i18n.Tf(step.label, step.count))
		}
	}
	if note := sharedOneLine(progress.Note, 180); note != "" {
		steps = append(steps, strings.TrimRight(note, ".。"))
	}
	if len(steps) > 0 {
		e.send(p, replyCtx, e.i18n.Tf(MsgSharedLiveProgress, title, strings.Join(steps, "，")))
	}
}

func (e *Engine) persistSharedLivePreference(p Platform, msg *Message, current *Session, settings SharedChatSettings, model, effort bool) bool {
	root, _ := e.sharedWorkflow(p, msg.UserID)
	target, _ := sharedChatHost(root, settings.Host)
	live, enabled := liveChatAgent(target)
	threadID := current.GetAgentSessionID()
	if !enabled || threadID == "" || threadID == ContinueSession {
		return true
	}
	ctx, cancel := context.WithTimeout(e.ctx, 12*time.Second)
	defer cancel()
	if err := live.SetSharedLivePreferences(ctx, threadID, settings, model, effort); err != nil {
		slog.Warn("set shared Codex turn preference", "error", err)
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedLivePreferenceFailed))
		return false
	}
	return true
}
