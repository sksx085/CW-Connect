package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/chenhg5/cc-connect/core"
)

func (a *Agent) SharedLiveReply(ctx context.Context, threadID, turnID string) (reply core.SharedLiveReply, err error) {
	err = a.withSharedDaemon(ctx, func(rpc *liveDaemonRPC) error {
		thread, metadataErr := rpc.thread(ctx, "thread/read", map[string]any{"threadId": threadID})
		reply, err = rpc.readLiveReply(ctx, threadID, turnID)
		if err != nil {
			return err
		}
		if metadataErr == nil {
			reply.WorkDir = thread.Cwd
			metadataErr = rpc.readLiveReplyMetadata(ctx, thread, turnID, &reply)
		}
		if metadataErr != nil {
			slog.Debug("read Codex turn footer", "error", metadataErr)
		}
		return nil
	})
	return
}

func (rpc *liveDaemonRPC) readLiveReply(ctx context.Context, threadID, turnID string) (core.SharedLiveReply, error) {
	var reply core.SharedLiveReply
	var items []liveItem
	cursor, legacy := "", ""
	for {
		page, next, err := rpc.liveItemsPage(ctx, threadID, turnID, cursor)
		if err != nil {
			if reply.Text == "" && legacy == "" {
				return reply, err
			}
			slog.Debug("read remaining Codex turn items", "error", err)
			break
		}
		items = append(items, page...)
		for _, item := range page {
			if item.Type == "contextCompaction" {
				reply.Compacted = true
			}
			if item.Type != "agentMessage" || strings.TrimSpace(item.Text) == "" {
				continue
			}
			if item.Phase == "final_answer" && reply.Text == "" {
				reply.Text = item.Text
			}
			if item.Phase == "" && legacy == "" {
				legacy = item.Text
			}
		}
		if next == "" || next == cursor {
			break
		}
		cursor = next
	}
	if reply.Text == "" {
		reply.Text = legacy
	}
	slices.Reverse(items)
	reply.Progress = summarizeLiveItems(items, nil)
	return reply, nil
}

func (rpc *liveDaemonRPC) liveItemsPage(ctx context.Context, threadID, turnID, cursor string) ([]liveItem, string, error) {
	var page struct {
		Data []struct {
			Item liveItem `json:"item"`
		} `json:"data"`
		Next string `json:"nextCursor"`
	}
	params := map[string]any{
		"threadId": threadID, "turnId": turnID, "sortDirection": "desc", "limit": 30,
		"deferOutput": map[string]bool{"commandExecution": true, "mcpToolCall": true},
	}
	if cursor != "" {
		params["cursor"] = cursor
	}
	if err := rpc.call(ctx, "thread/items/list", params, &page); err != nil {
		return nil, "", err
	}
	items := make([]liveItem, 0, len(page.Data))
	for _, row := range page.Data {
		items = append(items, row.Item)
	}
	return items, page.Next, nil
}

func (rpc *liveDaemonRPC) readLiveReplyMetadata(ctx context.Context, thread liveThread, turnID string, reply *core.SharedLiveReply) error {
	path := thread.Path
	name := filepath.Base(path)
	if !filepath.IsAbs(path) || !strings.HasPrefix(name, "rollout-") || !strings.HasSuffix(name, "-"+thread.ID+".jsonl") {
		return nil
	}
	data, home, err := rpc.readLiveRolloutTail(ctx, path)
	if err != nil {
		return err
	}
	reply.HomeDir = home
	readLiveTurnMetadata(data, turnID, reply)
	return nil
}

func (rpc *liveDaemonRPC) readLiveRolloutTail(ctx context.Context, path string) ([]byte, string, error) {
	if rpc.remote != nil {
		quoted := shellQuote(path)
		script := fmt.Sprintf("test -f %s && printf '%%s\\n' \"$HOME\" && tail -c %d %s", quoted, codexRolloutTailBytes, quoted)
		raw, err := rpc.remote.command(ctx, script).Output()
		if err != nil {
			return nil, "", fmt.Errorf("read remote Codex rollout: %w", err)
		}
		home, data, _ := bytes.Cut(raw, []byte{'\n'})
		if int64(len(data)) == codexRolloutTailBytes {
			_, data, _ = bytes.Cut(data, []byte{'\n'})
		}
		return data, string(home), nil
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, "", fmt.Errorf("stat Codex rollout: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, "", fmt.Errorf("Codex rollout is not a regular file")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, "", fmt.Errorf("open Codex rollout: %w", err)
	}
	defer file.Close()
	data, err := readCodexRolloutTail(file)
	return data, "", err
}

// Token count records do not carry an ID of their own. Attribute them only
// to the turn delimited by task events and turn context, even if the queue
// has already started another model request by the time WeChat reads them.
func readLiveTurnMetadata(data []byte, turnID string, reply *core.SharedLiveReply) {
	var current string
	var usage *core.ContextUsage
	for _, line := range bytes.Split(data, []byte{'\n'}) {
		var record struct {
			Type    string          `json:"type"`
			Payload json.RawMessage `json:"payload"`
		}
		if json.Unmarshal(line, &record) != nil {
			continue
		}
		if record.Type == "turn_context" {
			var turn struct {
				ID     string `json:"turn_id"`
				Model  string `json:"model"`
				Effort string `json:"effort"`
				Cwd    string `json:"cwd"`
			}
			if json.Unmarshal(record.Payload, &turn) != nil || turn.ID == "" {
				continue
			}
			if current != turn.ID {
				current, usage = turn.ID, nil
			}
			if turn.ID == turnID {
				reply.Model, reply.ReasoningEffort = turn.Model, turn.Effort
				if turn.Cwd != "" {
					reply.WorkDir = turn.Cwd
				}
			}
			continue
		}
		if record.Type != "event_msg" {
			continue
		}
		var event struct {
			Type string `json:"type"`
			ID   string `json:"turn_id"`
		}
		if json.Unmarshal(record.Payload, &event) != nil {
			continue
		}
		switch event.Type {
		case "task_started", "turn_started":
			current, usage = event.ID, nil
		case "token_count":
			if current == "" || current == turnID {
				if latest := parseContextUsageFromRolloutLine(line); latest != nil {
					usage = latest
				}
			}
		case "task_complete", "turn_completed":
			if event.ID == turnID && (current == "" || current == turnID) {
				reply.Usage = usage
			}
			if current == "" || current == event.ID {
				current, usage = "", nil
			}
		}
	}
	if current == turnID && usage != nil {
		reply.Usage = usage
	}
}
