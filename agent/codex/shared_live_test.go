package codex

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/core"
	"github.com/gorilla/websocket"
)

func liveTestRPC(t *testing.T, serve func(string, json.RawMessage) any) *liveDaemonRPC {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrader := websocket.Upgrader{}
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer ws.Close()
		for {
			var request struct {
				ID     int             `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if err := ws.ReadJSON(&request); err != nil {
				return
			}
			response := map[string]any{"id": request.ID, "result": serve(request.Method, request.Params)}
			if err := ws.WriteJSON(response); err != nil {
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return &liveDaemonRPC{ws: conn}
}

func TestLiveSnapshotOnlyIncludesPublicProgressAndQueueState(t *testing.T) {
	rpc := liveTestRPC(t, func(method string, params json.RawMessage) any {
		switch method {
		case "thread/read":
			return json.RawMessage(`{"thread":{"id":"shared","status":{"type":"active","activeFlags":["waitingOnApproval"]}}}`)
		case "thread/turns/list":
			if strings.Contains(string(params), `"summary"`) {
				return json.RawMessage(`{"data":[{"id":"live","status":"inProgress","items":[
					{"type":"reasoning","text":"private-thought","summary":["private-summary"]},
					{"type":"commandExecution","status":"completed","command":"private-command"},
					{"type":"fileChange","status":"completed","changes":["private-edit"]},
					{"type":"agentMessage","phase":"commentary","text":"Checking the current results"},
					{"type":"mcpToolCall","status":"inProgress","arguments":"private-tool"}]}]}`)
			}
			return json.RawMessage(`{"data":[{"id":"live","status":"inProgress"},{"id":"old","status":"completed"}]}`)
		case "thread/queue/list":
			return json.RawMessage(`{"data":[{"id":"1","clientUserMessageId":"q","input":[{"type":"text","text":"private-queued"}]}]}`)
		default:
			t.Errorf("Unexpected daemon method %s", method)
			return nil
		}
	})
	snapshot, err := rpc.snapshot(context.Background(), "shared")
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Status != "active" || snapshot.Pending != 1 || len(snapshot.WaitingFor) != 1 || len(snapshot.RecentTurns) != 2 {
		t.Fatalf("Unexpected state: %+v", snapshot)
	}
	want := core.SharedLiveProgress{Commands: 1, Edits: 1, Note: "Checking the current results"}
	if snapshot.RecentTurns[0].Progress != want {
		t.Fatalf("Progress = %+v, want %+v", snapshot.RecentTurns[0].Progress, want)
	}
}

func TestLiveInsertTargetsOnlyTheCurrentNativeTurn(t *testing.T) {
	for _, status := range []string{"active", "idle"} {
		t.Run(status, func(t *testing.T) {
			rpc := liveTestRPC(t, func(method string, params json.RawMessage) any {
				switch method {
				case "thread/read":
					return map[string]any{"thread": map[string]any{"id": "same-thread", "status": map[string]string{"type": status}}}
				case "thread/turns/list":
					return json.RawMessage(`{"data":[{"id":"desktop-turn","status":"inProgress"}]}`)
				case "turn/steer":
					for _, want := range []string{`"threadId":"same-thread"`, `"expectedTurnId":"desktop-turn"`, `"text":"supplement"`} {
						if !strings.Contains(string(params), want) {
							t.Errorf("Steer request %s is missing %s", params, want)
						}
					}
					return json.RawMessage(`{"turnId":"desktop-turn"}`)
				default:
					t.Errorf("Unexpected daemon method %s", method)
					return nil
				}
			})
			err := rpc.insert(context.Background(), "same-thread", core.SharedLiveInput{ID: "client", Text: "supplement", Insert: true})
			if (status == "active" && err != nil) || (status == "idle" && !errors.Is(err, core.ErrSharedLiveNoActiveTurn)) {
				t.Fatalf("Unexpected insertion result: %v", err)
			}
		})
	}
}
