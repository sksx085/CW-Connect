package codex

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/chenhg5/cc-connect/core"
)

func (a *Agent) ReadSharedGoal(ctx context.Context, threadID string) (*core.SharedChatGoal, error) {
	var response struct {
		Goal *core.SharedChatGoal `json:"goal"`
	}
	err := a.withSharedDaemon(ctx, func(rpc *liveDaemonRPC) error {
		return rpc.call(ctx, "thread/goal/get", map[string]any{"threadId": threadID}, &response)
	})
	return response.Goal, sharedCodexCommandError(err)
}

func (a *Agent) UpdateSharedGoal(ctx context.Context, threadID string, settings core.SharedChatSettings, update core.SharedGoalUpdate) (core.SharedChatGoal, error) {
	var response struct {
		Goal core.SharedChatGoal `json:"goal"`
	}
	err := a.withSharedDaemonWrite(func() error {
		return a.withSharedDaemon(ctx, func(rpc *liveDaemonRPC) error {
			if update.Activate {
				if _, err := a.loadSharedLiveThread(ctx, rpc, threadID, settings); err != nil {
					return err
				}
				if settings.Permission != "" {
					if err := rpc.setPermission(ctx, threadID, settings.Permission); err != nil {
						return err
					}
				}
				if err := rpc.setPreferences(ctx, threadID, settings, settings.Model != "", settings.ReasoningEffort != ""); err != nil {
					return err
				}
			}
			params := map[string]any{"threadId": threadID, "origin": "user"}
			if update.Objective != "" {
				params["objective"] = update.Objective
			}
			if update.Status != "" {
				params["status"] = update.Status
			}
			if err := rpc.call(ctx, "thread/goal/set", params, &response); err != nil {
				return err
			}
			if response.Goal.Objective == "" {
				return errors.New("Codex daemon did not confirm the goal")
			}
			return nil
		})
	})
	return response.Goal, sharedCodexCommandError(err)
}

func (a *Agent) ClearSharedGoal(ctx context.Context, threadID string) (bool, error) {
	var response struct {
		Cleared bool `json:"cleared"`
	}
	err := a.withSharedDaemonWrite(func() error {
		return a.withSharedDaemon(ctx, func(rpc *liveDaemonRPC) error {
			return rpc.call(ctx, "thread/goal/clear", map[string]any{"threadId": threadID, "origin": "user"}, &response)
		})
	})
	return response.Cleared, sharedCodexCommandError(err)
}

func (a *Agent) RenameSharedChat(ctx context.Context, threadID, name string) error {
	err := a.withSharedDaemonWrite(func() error {
		return a.withSharedDaemon(ctx, func(rpc *liveDaemonRPC) error {
			return rpc.call(ctx, "thread/name/set", map[string]any{"threadId": threadID, "name": name}, nil)
		})
	})
	return sharedCodexCommandError(err)
}

func (a *Agent) CompactSharedChat(ctx context.Context, threadID string, settings core.SharedChatSettings) error {
	err := a.withSharedDaemonWrite(func() error {
		return a.withSharedDaemon(ctx, func(rpc *liveDaemonRPC) error {
			params := map[string]any{"threadId": threadID}
			thread, err := rpc.thread(ctx, "thread/read", params)
			if err != nil {
				return err
			}
			if thread.Status.Type == "active" {
				return core.ErrSharedCodexCommandBusy
			}
			queue, err := rpc.queue(ctx, threadID)
			if err != nil {
				return err
			}
			if len(queue) > 0 {
				return core.ErrSharedCodexCommandBusy
			}
			thread, err = a.loadSharedLiveThread(ctx, rpc, threadID, settings)
			if err != nil {
				return err
			}
			if thread.Status.Type != "idle" {
				return core.ErrSharedCodexCommandBusy
			}
			return rpc.call(ctx, "thread/compact/start", params, nil)
		})
	})
	return sharedCodexCommandError(err)
}

func sharedCodexCommandError(err error) error {
	var rpcErr *liveDaemonError
	if errors.As(err, &rpcErr) {
		message := strings.ToLower(rpcErr.Message)
		switch {
		case rpcErr.Code == -32601 || strings.Contains(message, "goals feature is disabled"):
			return fmt.Errorf("%w: %w", core.ErrSharedCodexCommandUnavailable, err)
		case strings.Contains(message, "already has an active writer"):
			return fmt.Errorf("%w: %w", core.ErrSharedLiveOtherWriter, err)
		}
	}
	if timedOutLiveThreadMethod(err) != "" {
		return sharedDaemonStalled("could not check the thread for this command", err)
	}
	return err
}

var (
	_ core.SharedGoalAgent            = (*Agent)(nil)
	_ core.SharedLiveMaintenanceAgent = (*Agent)(nil)
)
