package codex

import (
	"bufio"
	"context"
	"io"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func (a *Agent) SharedChatsEnabled() bool { return a.sharedChats }

func (a *Agent) sharedChatMetadata(ctx context.Context, client, method string, params any, result any) error {
	if a.sharedLive {
		return a.withSharedDaemon(ctx, func(rpc *liveDaemonRPC) error {
			return rpc.call(ctx, method, params, result)
		})
	}
	return a.withMetadataAppServer(ctx, client, func(stdin io.Writer, reader *bufio.Reader) error {
		return rpcRequestOverIO(stdin, reader, 2, method, params, result)
	})
}

func (a *Agent) ListSharedChats(ctx context.Context, query core.SharedChatQuery) (core.SharedChatPage, error) {
	var result core.SharedChatPage
	params := map[string]any{
		"limit": query.Limit, "sortKey": "updated_at", "archived": query.Archived,
		"currentAccountOnly": true, "useStateDbOnly": true,
		"modelProviders": []string{},
		"sourceKinds":    []string{"cli", "vscode", "exec", "appServer"},
	}
	if query.WorkDir != "" {
		params["cwd"] = query.WorkDir
	}
	if query.Keyword != "" {
		params["searchTerm"] = query.Keyword
	}
	if query.Cursor != "" {
		params["cursor"] = query.Cursor
	}
	var page struct {
		Data []struct {
			liveThread
			Name      string `json:"name"`
			Preview   string `json:"preview"`
			UpdatedAt int64  `json:"updatedAt"`
		} `json:"data"`
		Next string `json:"nextCursor"`
	}
	if err := a.sharedChatMetadata(ctx, "cc-connect-shared-chat-list", "thread/list", params, &page); err != nil {
		return result, err
	}
	result.Next = page.Next
	for _, thread := range page.Data {
		if thread.ID == "" {
			continue
		}
		title := strings.TrimSpace(thread.Name)
		if title == "" {
			title = strings.TrimSpace(thread.Preview)
		}
		chat := core.SharedChat{ID: thread.ID, Title: title, WorkDir: thread.Cwd,
			UpdatedAt: time.Unix(thread.UpdatedAt, 0), Archived: query.Archived}
		if a.sharedLive {
			chat.Live = &core.SharedLiveSnapshot{Status: thread.Status.Type, WaitingFor: thread.Status.Flags}
		}
		result.Chats = append(result.Chats, chat)
	}
	return result, nil
}

func (a *Agent) ReadSharedHistory(ctx context.Context, threadID, cursor string, limit int) (core.SharedHistoryPage, error) {
	var result core.SharedHistoryPage
	params := map[string]any{
		"threadId": threadID, "limit": limit, "sortDirection": "desc", "itemsView": "full",
	}
	if cursor != "" {
		params["cursor"] = cursor
	}
	var page struct {
		Data []struct {
			StartedAt int64 `json:"startedAt"`
			Items     []struct {
				Type    string `json:"type"`
				Text    string `json:"text"`
				Phase   string `json:"phase"`
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"items"`
		} `json:"data"`
		Next string `json:"nextCursor"`
	}
	if err := a.sharedChatMetadata(ctx, "cc-connect-shared-chat-history", "thread/turns/list", params, &page); err != nil {
		return result, err
	}
	result.Next = page.Next
	for i := len(page.Data) - 1; i >= 0; i-- {
		turn := page.Data[i]
		for _, item := range turn.Items {
			text, role := item.Text, "assistant"
			switch item.Type {
			case "agentMessage":
				if a.sharedLive && item.Phase == "commentary" {
					continue
				}
			case "userMessage":
				role = "user"
				var parts []string
				for _, part := range item.Content {
					if part.Type == "text" {
						parts = append(parts, part.Text)
					}
				}
				text = strings.Join(parts, "\n")
			default:
				continue
			}
			if strings.TrimSpace(text) != "" {
				result.Entries = append(result.Entries, core.HistoryEntry{
					Role: role, Content: text, Timestamp: time.Unix(turn.StartedAt, 0),
				})
			}
		}
	}
	return result, nil
}
