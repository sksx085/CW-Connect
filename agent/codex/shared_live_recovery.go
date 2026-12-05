package codex

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

const sharedDaemonRecoverInterval = 3 * time.Minute

type liveDaemonRestart func(context.Context, func(context.Context) error) error

type liveDaemonRecovery struct {
	connect        func(context.Context, func(*liveDaemonRPC) error) error
	prepareRestart func(context.Context) (liveDaemonRestart, error)
}

func (a *Agent) sharedLiveRecovery() liveDaemonRecovery {
	return liveDaemonRecovery{
		connect: a.withSharedDaemon, prepareRestart: a.prepareSharedDaemonRestart,
	}
}

func timedOutLiveThreadMethod(err error) string {
	var read *liveDaemonReadError
	if !errors.As(err, &read) {
		return ""
	}
	var network net.Error
	if !os.IsTimeout(read.cause) && !(errors.As(read.cause, &network) && network.Timeout()) {
		return ""
	}
	switch read.method {
	case "thread/read", "thread/turns/list", "thread/queue/list", "thread/queue/add":
		return read.method
	default:
		return ""
	}
}

func sharedDaemonStalled(reason string, cause error) error {
	return fmt.Errorf("%w (%s): %w", core.ErrSharedLiveDaemonStalled, reason, cause)
}

func (a *Agent) withSharedDaemonWrite(use func() error) error {
	if !a.sharedDaemonWrites.TryRLock() {
		return core.ErrSharedLiveDaemonStalled
	}
	defer a.sharedDaemonWrites.RUnlock()
	return use()
}

func (a *Agent) readSharedLive(ctx context.Context, threadID string, daemon liveDaemonRecovery) (core.SharedLiveSnapshot, error) {
	var snapshot core.SharedLiveSnapshot
	read := func() error {
		return daemon.connect(ctx, func(rpc *liveDaemonRPC) error {
			var err error
			snapshot, err = rpc.snapshot(ctx, threadID)
			return err
		})
	}
	err := read()
	method := timedOutLiveThreadMethod(err)
	if method == "" {
		return snapshot, err
	}
	if err := a.recoverSharedDaemon(ctx, threadID, method, err, daemon); err != nil {
		return snapshot, err
	}
	if err := read(); err != nil {
		return snapshot, sharedDaemonStalled("could not read the thread after recovery", err)
	}
	return snapshot, nil
}

func (a *Agent) submitSharedLive(ctx context.Context, threadID string, settings core.SharedChatSettings, input core.SharedLiveInput, daemon liveDaemonRecovery) (core.SharedLiveSubmission, error) {
	result := core.SharedLiveSubmission{ThreadID: threadID, Position: -1}
	if threadID == "" && input.Insert {
		return result, core.ErrSharedLiveNoActiveTurn
	}
	started := time.Now()
	submit := func(retryMethod string) error {
		return a.withSharedDaemonWrite(func() error {
			return daemon.connect(ctx, func(rpc *liveDaemonRPC) error {
				if input.Insert {
					return rpc.insert(ctx, result.ThreadID, input)
				}
				if retryMethod != "" {
					position, found, err := rpc.findSharedSubmission(ctx, result.ThreadID, input.ID, retryMethod == "thread/queue/add", started)
					if err != nil {
						return sharedDaemonStalled("could not check whether the previous message was accepted", err)
					}
					if found {
						result.Position = position
						return nil
					}
				}
				var err error
				result, err = a.queueSharedLive(ctx, rpc, result.ThreadID, settings, input)
				return err
			})
		})
	}
	err := submit("")
	method := timedOutLiveThreadMethod(err)
	if method == "" {
		return result, err
	}
	if input.Insert || result.ThreadID == "" || input.ID == "" {
		return result, sharedDaemonStalled("insertion or submission cannot be retried safely", err)
	}
	if err := a.recoverSharedDaemon(ctx, result.ThreadID, method, err, daemon); err != nil {
		return result, err
	}
	if err := submit(method); timedOutLiveThreadMethod(err) != "" {
		return result, sharedDaemonStalled("submission timed out again after recovery", err)
	} else {
		return result, err
	}
}

func (a *Agent) recoverSharedDaemon(ctx context.Context, threadID, method string, cause error, daemon liveDaemonRecovery) error {
	if a.sharedSSH != nil || a.sharedChatSocket != "" || threadID == "" {
		return sharedDaemonStalled("automatic recovery requires a local managed daemon", cause)
	}
	if ctx.Err() != nil || !a.recoverMu.TryLock() {
		return sharedDaemonStalled("another recovery is running or the request ended", cause)
	}
	defer a.recoverMu.Unlock()
	if time.Since(a.lastRecoverAt) < sharedDaemonRecoverInterval {
		return sharedDaemonStalled("automatic recovery is cooling down", cause)
	}
	a.lastRecoverAt = time.Now()

	prepareCtx, cancelPrepare := context.WithTimeout(ctx, 3*time.Second)
	restart, err := daemon.prepareRestart(prepareCtx)
	cancelPrepare()
	if err != nil {
		return sharedDaemonStalled("could not verify the local managed daemon", errors.Join(cause, err))
	}

	// The short RPC deadline is separate from the connection deadline so that
	// cancellation of the proxy cannot be mistaken for a stalled thread.
	probeCtx, cancelProbe := context.WithTimeout(ctx, 5*time.Second)
	initialized := false
	probeErr := daemon.connect(probeCtx, func(rpc *liveDaemonRPC) error {
		initialized = true
		readCtx, cancel := context.WithTimeout(probeCtx, 2*time.Second)
		defer cancel()
		_, err := rpc.thread(readCtx, "thread/read", map[string]any{"threadId": threadID})
		if err != nil {
			return err
		}
		switch method {
		case "thread/queue/add", "thread/queue/list":
			_, err = rpc.queue(readCtx, threadID)
		case "thread/turns/list":
			_, err = rpc.turns(readCtx, threadID, "notLoaded", 1)
		}
		return err
	})
	cancelProbe()
	if probeErr == nil && initialized {
		return nil // The thread responds on a fresh connection. No restart is necessary.
	}
	if !initialized || timedOutLiveThreadMethod(probeErr) == "" || ctx.Err() != nil {
		return sharedDaemonStalled("could not confirm a stall isolated to this thread", errors.Join(cause, probeErr))
	}

	// Keep this bridge from loading another thread or adding work between the
	// idle check and the restart. Other App Servers are left alone.
	if !a.sharedDaemonWrites.TryLock() {
		return sharedDaemonStalled("the daemon is handling another submission", cause)
	}
	defer a.sharedDaemonWrites.Unlock()
	confirmIdle := func(ctx context.Context) error {
		idleCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		return daemon.connect(idleCtx, func(rpc *liveDaemonRPC) error {
			return rpc.confirmLoadedThreadsIdle(idleCtx)
		})
	}
	if err := confirmIdle(ctx); err != nil {
		return sharedDaemonStalled("restart deferred because the daemon was busy or could not be verified idle", errors.Join(cause, err))
	}
	if err := restart(ctx, confirmIdle); err != nil {
		return sharedDaemonStalled("could not safely restart the local managed daemon", errors.Join(cause, err))
	}
	slog.Info("restarted stalled shared Codex daemon", "method", method)
	return nil
}

func (rpc *liveDaemonRPC) confirmLoadedThreadsIdle(ctx context.Context) error {
	cursor := ""
	for {
		var page struct {
			IDs  []string `json:"data"`
			Next string   `json:"nextCursor"`
		}
		params := map[string]any{"limit": 100}
		if cursor != "" {
			params["cursor"] = cursor
		}
		if err := rpc.call(ctx, "thread/loaded/list", params, &page); err != nil {
			return err
		}
		if page.IDs == nil || (page.Next != "" && page.Next == cursor) {
			return errors.New("invalid loaded thread inventory")
		}
		for _, id := range page.IDs {
			thread, err := rpc.thread(ctx, "thread/read", map[string]any{"threadId": id})
			if err != nil {
				return err
			}
			if len(thread.Status.Flags) > 0 || (thread.Status.Type != "idle" && thread.Status.Type != "notLoaded") {
				return errors.New("a loaded thread may still have work in progress")
			}
		}
		if page.Next == "" {
			return nil
		}
		cursor = page.Next
	}
}

// The native queue removes a message after it starts a turn. Reconcile a
// timed-out write against both the queue and dispatched user items.
func (rpc *liveDaemonRPC) findSharedSubmission(ctx context.Context, threadID, clientID string, checkHistory bool, started time.Time) (int, bool, error) {
	cursor, position := "", 0
	for {
		var page struct {
			Data []liveQueuedSubmission `json:"data"`
			Next string                 `json:"nextCursor"`
		}
		params := map[string]any{"threadId": threadID, "limit": 100}
		if cursor != "" {
			params["cursor"] = cursor
		}
		if err := rpc.call(ctx, "thread/queue/list", params, &page); err != nil {
			return -1, false, err
		}
		if page.Data == nil || (page.Next != "" && page.Next == cursor) {
			return -1, false, errors.New("invalid native queue inventory")
		}
		for _, item := range page.Data {
			position++
			if item.ClientID == clientID {
				return position, true, nil
			}
		}
		if page.Next == "" {
			break
		}
		cursor = page.Next
	}
	if !checkHistory {
		return -1, false, nil
	}

	cursor = ""
	for {
		var page struct {
			Data []liveTurn `json:"data"`
			Next string     `json:"nextCursor"`
		}
		params := map[string]any{"threadId": threadID, "limit": 12, "sortDirection": "desc", "itemsView": "full"}
		if cursor != "" {
			params["cursor"] = cursor
		}
		if err := rpc.call(ctx, "thread/turns/list", params, &page); err != nil {
			return -1, false, err
		}
		if page.Data == nil || (page.Next != "" && page.Next == cursor) {
			return -1, false, errors.New("invalid turn history during submission reconciliation")
		}
		for _, turn := range page.Data {
			hasUserItem := false
			for _, item := range turn.Items {
				if item.Type == "userMessage" {
					hasUserItem = true
					if item.ClientID == clientID {
						return 0, true, nil
					}
				}
			}
			if turn.StartedAt != nil && *turn.StartedAt < started.Unix() {
				return -1, false, nil
			}
			if !hasUserItem && (turn.Status == "inProgress" || turn.hasUnfinishedHistory()) {
				return -1, false, errors.New("a newly dispatched turn has not recorded its user input yet")
			}
		}
		if page.Next == "" {
			return -1, false, nil
		}
		cursor = page.Next
	}
}
