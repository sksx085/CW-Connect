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

const maxSharedProgressUpdatesPerTurn = 2

// Leave time for a thread-specific probe, a checked daemon restart and one retry.
const sharedLiveRequestTimeout = 55 * time.Second

type sharedLiveFeedback struct {
	turnID   string
	lastAt   time.Time
	sent     int
	baseline SharedLiveProgress
	reported SharedLiveProgress
}

func (f *sharedLiveFeedback) due(now time.Time, turn SharedLiveTurn, interval time.Duration) bool {
	if turn.ID != f.turnID {
		*f = sharedLiveFeedback{turnID: turn.ID, lastAt: now}
		return false
	}
	if interval <= 0 || now.Sub(f.lastAt) < interval {
		return false
	}
	f.lastAt = now
	return true
}

func (f *sharedLiveFeedback) progressForUpdate(now time.Time, turn SharedLiveTurn, interval time.Duration, recordedElsewhere, previouslySeen bool) (SharedLiveProgress, bool) {
	if turn.ID != f.turnID {
		*f = sharedLiveFeedback{turnID: turn.ID, lastAt: now}
		if recordedElsewhere && previouslySeen && (turn.StartedAt.IsZero() || now.Sub(turn.StartedAt) > interval) {
			// An unfinished record can survive a stopped process. Require
			// new activity before reporting previously saved progress.
			f.baseline = turn.Progress
		}
	}
	if f.sent >= maxSharedProgressUpdatesPerTurn {
		return SharedLiveProgress{}, false
	}
	progress := turn.Progress.since(f.reported)
	if recordedElsewhere && (progress == (SharedLiveProgress{}) || turn.Progress.since(f.baseline) == (SharedLiveProgress{})) {
		return SharedLiveProgress{}, false
	}
	return progress, f.due(now, turn, interval)
}

func (p SharedLiveProgress) since(previous SharedLiveProgress) SharedLiveProgress {
	p.Commands = max(0, p.Commands-previous.Commands)
	p.Searches = max(0, p.Searches-previous.Searches)
	p.Edits = max(0, p.Edits-previous.Edits)
	p.ExternalTools = max(0, p.ExternalTools-previous.ExternalTools)
	if p.Note == previous.Note {
		p.Note = ""
	}
	return p
}

func (p SharedLiveProgress) merge(other SharedLiveProgress) SharedLiveProgress {
	p.Commands = max(p.Commands, other.Commands)
	p.Searches = max(p.Searches, other.Searches)
	p.Edits = max(p.Edits, other.Edits)
	p.ExternalTools = max(p.ExternalTools, other.ExternalTools)
	if other.Note != "" {
		p.Note = other.Note
	}
	return p
}

type sharedLiveWatchKey struct {
	peer, host, thread string
}

type sharedLiveWatch struct {
	key       sharedLiveWatchKey
	sessionID string
	title     string
	userID    string
	agent     SharedLiveChatAgent
	platform  Platform

	mu            sync.Mutex
	replyCtx      any
	touched       time.Time
	closed        bool
	resetBaseline bool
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
	// Keep the inbound acknowledgement ahead of notifications from a turn
	// that can finish immediately after the native server accepts it.
	menu.deliveryMu.Lock()
	defer menu.deliveryMu.Unlock()
	settings := session.sharedChatSettings()
	threadID := session.GetAgentSessionID()
	if threadID == ContinueSession {
		threadID = ""
	}
	timeout := sharedLiveRequestTimeout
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
			if errors.Is(err, ErrSharedLiveDaemonStalled) {
				slog.Warn("read shared Codex live status", "project", e.name, "error", err)
				e.ensureSharedLiveWatch(p, msg, session, agent, nil)
				e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedLiveDaemonStalled))
				return true
			}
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
		case errors.Is(err, ErrSharedLiveDaemonStalled):
			slog.Warn("shared Codex message acknowledgement failed", "project", e.name, "operation", operation, "error", err)
			e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSharedLiveDaemonStalled))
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
	e.showSharedLiveStatusWithOptions(p, msg, session, agent, false)
}

func (e *Engine) showSharedLiveStatusOnSwitch(p Platform, msg *Message, session *Session, agent SharedLiveChatAgent) {
	e.showSharedLiveStatusWithOptions(p, msg, session, agent, true)
}

func (e *Engine) showSharedLiveStatusWithOptions(p Platform, msg *Message, session *Session, agent SharedLiveChatAgent, resetBaseline bool) {
	threadID := session.GetAgentSessionID()
	if threadID == "" || threadID == ContinueSession {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgSessionNotStarted))
		return
	}
	ctx, cancel := context.WithTimeout(e.ctx, sharedLiveRequestTimeout)
	defer cancel()
	snapshot, err := agent.ReadSharedLive(ctx, threadID)
	if err != nil {
		slog.Warn("read shared Codex live status", "project", e.name, "error", err)
		e.ensureSharedLiveWatchWithOptions(p, msg, session, agent, nil, resetBaseline)
		key := MsgSharedLiveUnavailable
		if errors.Is(err, ErrSharedLiveDaemonStalled) {
			key = MsgSharedLiveDaemonStalled
		}
		e.reply(p, msg.ReplyCtx, e.i18n.T(key))
		return
	}
	e.ensureSharedLiveWatchWithOptions(p, msg, session, agent, &snapshot, resetBaseline)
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
	e.ensureSharedLiveWatchWithOptions(p, msg, session, agent, initial, false)
}

func (e *Engine) ensureSharedLiveWatchWithOptions(p Platform, msg *Message, session *Session, agent SharedLiveChatAgent, initial *SharedLiveSnapshot, resetBaseline bool) {
	key := sharedLiveWatchKey{peer: msg.SessionKey, host: session.sharedChatSettings().Host, thread: session.GetAgentSessionID()}
	if key.thread == "" || key.thread == ContinueSession {
		return
	}
	for {
		candidate := &sharedLiveWatch{
			key: key, sessionID: session.ID, title: sharedOneLine(session.GetName(), 45), agent: agent,
			userID: msg.UserID, platform: p, replyCtx: msg.ReplyCtx, touched: time.Now(),
		}
		existing, loaded := e.sharedLiveWatches.LoadOrStore(key, candidate)
		if !loaded {
			var seen map[string]bool
			var pending []sharedLiveCompletion
			if resetBaseline {
				// Switching chats starts from the target chat's current state
				// instead of replaying earlier turns completed before the switch.
				e.removeSharedLiveCheckpoint(candidate)
				if initial != nil {
					seen = sharedLiveSeenTurns(*initial)
					e.saveSharedLiveCheckpoint(candidate, seen, nil)
				}
			} else if saved := e.loadSharedLiveCheckpoint(candidate); saved != nil {
				seen = make(map[string]bool, len(saved.Seen))
				for _, id := range saved.Seen {
					seen[id] = true
				}
				pending = saved.Pending
			} else if initial != nil {
				seen = sharedLiveSeenTurns(*initial)
				// Save the baseline before the caller can add a new turn.
				e.saveSharedLiveCheckpoint(candidate, seen, nil)
			}
			go e.watchSharedLive(candidate, initial, seen, pending)
			return
		}
		watch := existing.(*sharedLiveWatch)
		watch.mu.Lock()
		closed := watch.closed
		if !closed {
			watch.title, watch.replyCtx, watch.touched = candidate.title, msg.ReplyCtx, time.Now()
			if resetBaseline {
				watch.resetBaseline = true
			}
		}
		watch.mu.Unlock()
		if !closed {
			return
		}
		e.sharedLiveWatches.CompareAndDelete(key, watch)
	}
}

func sharedLiveSeenTurns(snapshot SharedLiveSnapshot) map[string]bool {
	seen := make(map[string]bool)
	for _, turn := range snapshot.RecentTurns {
		if turn.ID != "" && endedSharedLiveTurn(turn.Status) != "" {
			seen[turn.ID] = true
		}
	}
	return seen
}

func (e *Engine) watchSharedLive(w *sharedLiveWatch, initial *SharedLiveSnapshot, seen map[string]bool, pending []sharedLiveCompletion) {
	defer e.sharedLiveWatches.CompareAndDelete(w.key, w)
	menu := e.sharedMenu(w.key.peer)
	var lastState MsgKey
	var lastTurnID string
	if initial != nil {
		lastState = sharedLiveState(*initial)
		if len(initial.RecentTurns) > 0 {
			lastTurnID = initial.RecentTurns[0].ID
		}
	}
	var feedback sharedLiveFeedback
	hadSnapshot := seen != nil
	firstSnapshot := initial == nil
	backoff, hasBackoff := w.platform.(OutboundBackoffReporter)
	routes, checksRoutes := w.platform.(OutboundReplyAvailability)
	outboundPaused := func() bool {
		return hasBackoff && time.Now().Before(backoff.OutboundBackoffUntil())
	}
	retryDelay := 4 * time.Second
	for e.ctx.Err() == nil {
		err := w.agent.WatchSharedLive(e.ctx, w.key.thread, func(snapshot SharedLiveSnapshot) bool {
			if e.ctx.Err() != nil {
				return false
			}
			retryDelay = 4 * time.Second
			state := sharedLiveState(snapshot)
			w.mu.Lock()
			doReset := w.resetBaseline
			w.resetBaseline = false
			w.mu.Unlock()
			if doReset {
				seen = sharedLiveSeenTurns(snapshot)
				pending = nil
				feedback = sharedLiveFeedback{}
				e.saveSharedLiveCheckpoint(w, seen, nil)
				lastState, hadSnapshot = state, true
			}
			if !hadSnapshot {
				seen = sharedLiveSeenTurns(snapshot)
				e.saveSharedLiveCheckpoint(w, seen, pending)
				lastState, hadSnapshot = state, true
			}
			before := len(pending)
			pending = enqueueSharedLiveCompletions(pending, snapshot, seen)
			if len(pending) != before {
				e.saveSharedLiveCheckpoint(w, seen, pending)
			}
			if outboundPaused() {
				return true
			}
			menu.deliveryMu.Lock()
			defer menu.deliveryMu.Unlock()
			if e.ctx.Err() != nil {
				return false
			}
			if outboundPaused() {
				return true
			}
			w.mu.Lock()
			replyCtx, touched, title := w.replyCtx, w.touched, w.title
			w.mu.Unlock()
			canDeliver := !checksRoutes || routes.OutboundReplyAvailable(replyCtx)
			if !canDeliver && len(pending) > 0 {
				return true
			}
			if title == "" || title == "session" {
				title = e.i18n.T(MsgSharedUntitled)
			}
			var current SharedLiveTurn
			if len(snapshot.RecentTurns) > 0 {
				current = snapshot.RecentTurns[0]
			}
			if len(pending) > 0 {
				for len(pending) > 0 {
					next := pending[0]
					turn := SharedLiveTurn{ID: next.ID, Status: next.Status}
					for _, recent := range snapshot.RecentTurns {
						if recent.ID == turn.ID {
							turn.Progress = recent.Progress
							break
						}
					}
					var reported SharedLiveProgress
					if turn.ID == feedback.turnID {
						reported = feedback.reported
					}
					if !e.reportSharedLiveCompletion(w, replyCtx, title, turn, endedSharedLiveTurn(turn.Status), reported) {
						return true
					}
					seen[turn.ID] = true
					pending = pending[1:]
					e.saveSharedLiveCheckpoint(w, seen, pending)
				}
				// Let the final answer close this batch. A later poll can
				// report activity for the next turn on its own interval.
				if state != MsgSharedLiveWaitingApproval && state != MsgSharedLiveWaitingInput {
					lastState = state
				}
				lastTurnID, firstSnapshot = current.ID, false
				feedback.lastAt = time.Now()
				return true
			}
			selected := e.sessions.ActiveSessionID(w.key.peer) == w.sessionID
			finished := seen[current.ID] || endedSharedLiveTurn(current.Status) != ""
			running := state == MsgSharedLiveRunning && current.Status == "inProgress"
			if canDeliver && !finished && state != lastState &&
				(state == MsgSharedLiveWaitingApproval || state == MsgSharedLiveWaitingInput || (selected && running)) {
				status := e.i18n.Tf(MsgSharedLiveStatus, e.i18n.T(state), snapshot.Pending)
				e.send(w.platform, replyCtx, e.i18n.Tf(MsgSharedLiveNotice, title, status))
			}
			lastState = state
			now := time.Now()
			recordedElsewhere := snapshot.Status == "notLoaded" && current.Status == "unverified" &&
				state != MsgSharedLiveWaitingApproval && state != MsgSharedLiveWaitingInput
			if canDeliver && selected && !finished && current.ID != "" && (running || recordedElsewhere) {
				interval, hint := e.sharedProgressSettings(w.key.peer)
				if progress, ready := feedback.progressForUpdate(now, current, interval, recordedElsewhere, firstSnapshot || current.ID == lastTurnID); ready {
					hint = hint && !e.commandDisabledFor(w.userID, "progress")
					if e.reportSharedLiveProgress(w, replyCtx, title, progress, hint) {
						feedback.sent++
						feedback.reported = feedback.reported.merge(current.Progress)
						feedback.baseline = SharedLiveProgress{}
					}
				}
			} else {
				// Paused turns and chats the user has left don't send
				// progress reminders. Allow an interval after returning.
				feedback.lastAt = now
			}
			lastTurnID = current.ID
			firstSnapshot = false
			if !selected && snapshot.Pending == 0 && snapshot.Status != "active" &&
				current.Status != "unverified" && current.Status != "inProgress" && time.Since(touched) > time.Minute {
				w.mu.Lock()
				defer w.mu.Unlock()
				if e.sessions.ActiveSessionID(w.key.peer) != w.sessionID && time.Since(w.touched) > time.Minute {
					w.closed = true
					e.removeSharedLiveCheckpoint(w)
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

func (e *Engine) reportSharedLiveCompletion(w *sharedLiveWatch, replyCtx any, title string, turn SharedLiveTurn, outcome MsgKey, reported SharedLiveProgress) bool {
	var reply SharedLiveReply
	if outcome == MsgSharedLiveCompleted {
		ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
		defer cancel()
		var err error
		reply, err = w.agent.SharedLiveReply(ctx, w.key.thread, turn.ID)
		if err != nil {
			slog.Warn("read finished shared Codex response", "error", err)
			return false
		}
	}
	status := e.i18n.T(outcome)
	if outcome == MsgSharedLiveCompleted && reply.Compacted && strings.TrimSpace(reply.Text) == "" {
		status = e.i18n.T(MsgCompressDone)
	}
	details := turn.Progress.merge(reply.Progress).since(reported)
	details.Note = ""
	if actions := e.sharedProgressText(details); actions != "" {
		status += " · " + actions
	}
	content := e.i18n.Tf(MsgSharedLiveNotice, title, status)
	if strings.TrimSpace(reply.Text) != "" {
		content += "\n\n" + reply.Text
	}
	return sendChunksWithStatusFooter(e.ctx, w.platform, replyCtx, content, e.sharedLiveReplyFooter(w.key.host, reply), e.sendWithError)
}

func (e *Engine) sharedLiveReplyFooter(host string, reply SharedLiveReply) string {
	if !e.replyFooterEnabled {
		return ""
	}
	var lines []string
	if e.showContextIndicator {
		if metrics := formatReplyMetricLine(reply.Model, reply.ReasoningEffort, reply.Usage); metrics != "" {
			lines = append(lines, metrics)
		}
	}
	if e.showWorkdirIndicator && reply.WorkDir != "" {
		dir := reply.WorkDir
		if host == "" {
			dir = compactReplyFooterPath(dir)
		} else if relative, ok := replyFooterHomeRelativePath(dir, reply.HomeDir); ok {
			dir = relative
		}
		lines = append(lines, dir)
	}
	return strings.Join(lines, "\n")
}

func (e *Engine) reportSharedLiveProgress(w *sharedLiveWatch, replyCtx any, title string, progress SharedLiveProgress, hint bool) bool {
	text := e.i18n.Tf(MsgSharedLiveNotice, title, e.i18n.T(MsgSharedLiveStillWorking))
	if detail := e.sharedProgressText(progress); detail != "" {
		text = e.i18n.Tf(MsgSharedLiveProgress, title, detail)
	}
	if hint {
		text += "\n" + e.i18n.T(MsgSharedProgressHint)
	}
	if err := e.sendWithError(w.platform, replyCtx, text); err != nil {
		slog.Debug("send shared Codex progress", "error", err)
		return false
	}
	if hint {
		e.sessions.saveSharedProgressPreference(w.key.peer, nil)
	}
	return true
}

func (e *Engine) sharedProgressText(progress SharedLiveProgress) string {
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
	if note := sharedOneLine(progress.Note, 100); note != "" {
		steps = append(steps, strings.TrimRight(note, ".。"))
	}
	return strings.Join(steps, e.i18n.T(MsgSharedProgressSeparator))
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
