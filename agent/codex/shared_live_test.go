package codex

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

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
			response := map[string]any{"id": request.ID}
			switch result := serve(request.Method, request.Params).(type) {
			case *liveDaemonError:
				response["error"] = map[string]any{"code": result.Code, "message": result.Message}
			default:
				response["result"] = result
			}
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
			return json.RawMessage(`{"data":[{"id":"live","status":"inProgress"},{"id":"old","status":"completed"}]}`)
		case "thread/items/list":
			return json.RawMessage(`{"data":[
				{"item":{"id":"r","type":"reasoning","text":"private-thought","summary":["private-summary"]}},
				{"item":{"id":"c","type":"commandExecution","status":"completed","command":"private-command"}},
				{"item":{"id":"f","type":"fileChange","status":"completed","changes":["private-edit"]}},
				{"item":{"id":"a","type":"agentMessage","phase":"commentary","text":"Checking the current results"}},
				{"item":{"id":"m","type":"mcpToolCall","status":"inProgress","arguments":"private-tool"}}
			]}`)
		case "thread/queue/list":
			return json.RawMessage(`{"data":[{"id":"1","clientUserMessageId":"q","input":[{"type":"text","text":"private-queued"}]}]}`)
		default:
			t.Errorf("Unexpected daemon method %s", method)
			return nil
		}
	})
	rpc.capture = &liveProgressCapture{threadID: "shared"}
	snapshot, err := rpc.snapshot(context.Background(), "shared")
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Status != "active" || snapshot.Pending != 1 || len(snapshot.WaitingFor) != 1 || len(snapshot.RecentTurns) != 2 {
		t.Fatalf("Unexpected state: %+v", snapshot)
	}
	want := core.SharedLiveProgress{Commands: 1, Edits: 1, ExternalTools: 1, Note: "Checking the current results"}
	if snapshot.RecentTurns[0].Progress != want {
		t.Fatalf("Progress = %+v, want %+v", snapshot.RecentTurns[0].Progress, want)
	}
}

func TestLiveReplyIncludesCallsFromBeforeTheFinalAnswer(t *testing.T) {
	rpc := liveTestRPC(t, func(method string, params json.RawMessage) any {
		if method != "thread/items/list" || !strings.Contains(string(params), `"turnId":"finished"`) {
			t.Errorf("Unexpected request: %s %s", method, params)
		}
		if strings.Contains(string(params), `"cursor":"earlier"`) {
			return json.RawMessage(`{"data":[
				{"item":{"id":"command","type":"commandExecution","status":"inProgress","command":"private command"}},
				{"item":{"id":"search","type":"webSearch","query":"private search"}}
			]}`)
		}
		return json.RawMessage(`{"data":[
			{"item":{"id":"answer","type":"agentMessage","phase":"final_answer","text":"**Result**\n\n- Shipped."}},
			{"item":{"id":"command","type":"commandExecution","status":"completed"}},
			{"item":{"id":"reasoning","type":"reasoning","text":"private reasoning"}}
		],"nextCursor":"earlier"}`)
	})
	reply, err := rpc.readLiveReply(context.Background(), "shared", "finished")
	if err != nil || reply.Text != "**Result**\n\n- Shipped." {
		t.Fatalf("reply = %+v, err = %v", reply, err)
	}
	if want := (core.SharedLiveProgress{Commands: 1, Searches: 1}); reply.Progress != want {
		t.Fatalf("progress = %+v, want %+v", reply.Progress, want)
	}
}

func TestLiveReplyMetricsBelongToTheFinishedTurn(t *testing.T) {
	data := []byte(`{"type":"event_msg","payload":{"type":"task_started","turn_id":"first"}}
{"type":"turn_context","payload":{"turn_id":"first","model":"model-first","effort":"high","cwd":"/workspace/first"}}
{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":100,"output_tokens":24,"cached_input_tokens":80,"cache_write_input_tokens":12,"total_tokens":124},"model_context_window":1000}}}
{"type":"event_msg","payload":{"type":"token_count","info":null}}
{"type":"event_msg","payload":{"type":"task_complete","turn_id":"first"}}
{"type":"event_msg","payload":{"type":"task_started","turn_id":"next"}}
{"type":"turn_context","payload":{"turn_id":"next","model":"model-next","effort":"low","cwd":"/workspace/next"}}
{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":200,"output_tokens":40,"total_tokens":240},"model_context_window":2000}}}
{"type":"event_msg","payload":{"type":"task_complete","turn_id":"next"}}
`)
	var reply core.SharedLiveReply
	readLiveTurnMetadata(data, "first", &reply)
	if reply.Model != "model-first" || reply.ReasoningEffort != "high" || reply.WorkDir != "/workspace/first" ||
		reply.Usage == nil || reply.Usage.OutputTokens != 24 || reply.Usage.CacheCreationInputTokens != 12 ||
		reply.Usage.CachedInputTokens != 80 || reply.Usage.ContextWindow != 1000 {
		t.Fatalf("wrong turn metadata: %+v, usage %+v", reply, reply.Usage)
	}
	var missing core.SharedLiveReply
	readLiveTurnMetadata(data, "unrelated", &missing)
	if missing.Model != "" || missing.Usage != nil {
		t.Fatalf("borrowed metadata from another turn: %+v", missing)
	}
}

func TestSharedLiveQueueKeepsTheOriginalThread(t *testing.T) {
	for _, tt := range []struct {
		name        string
		resumeError string
		otherWriter bool
		wantError   bool
		permission  core.SharedChatPermission
		wantCalls   []string
	}{
		{
			name:      "cold thread resumes and applies preferences",
			wantCalls: []string{"thread/read", "thread/resume", "thread/settings/update", "thread/queue/add", "thread/queue/list"},
		},
		{
			name:        "another writer can consume the original queue",
			resumeError: "thread-store conflict: thread fixture already has an active writer",
			otherWriter: true,
			wantCalls:   []string{"thread/read", "thread/resume", "thread/queue/add", "thread/queue/list"},
		},
		{
			name:        "other resume errors do not enqueue",
			resumeError: "cannot resume this thread",
			wantError:   true,
			wantCalls:   []string{"thread/read", "thread/resume"},
		},
		{
			name:       "resume applies selected permission before dispatch",
			permission: core.SharedChatPermissionWorkspace,
			wantCalls: []string{
				"thread/read", "thread/resume", "thread/settings/update",
				"thread/settings/update", "thread/queue/add", "thread/queue/list",
			},
		},
		{
			name:        "another writer cannot apply selected permissions",
			resumeError: "thread-store conflict: thread fixture already has an active writer",
			permission:  core.SharedChatPermissionReadOnly,
			wantError:   true,
			wantCalls:   []string{"thread/read", "thread/resume"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls := make(chan string, len(tt.wantCalls)+2)
			rpc := liveTestRPC(t, func(method string, params json.RawMessage) any {
				calls <- method
				if !strings.Contains(string(params), `"threadId":"shared"`) {
					t.Errorf("Method %s changed thread ID: %s", method, params)
				}
				switch method {
				case "thread/read":
					return json.RawMessage(`{"thread":{"id":"shared","cwd":"/workspace","status":{"type":"notLoaded"}}}`)
				case "thread/resume":
					if !strings.Contains(string(params), `"thread_unload_delay_secs":600`) {
						t.Errorf("Cold resume did not set a ten-minute idle timeout: %s", params)
					}
					if tt.permission != "" {
						sandbox, _ := sharedPermissionSandbox(tt.permission)
						if !strings.Contains(string(params), `"approvalPolicy":"never"`) ||
							!strings.Contains(string(params), `"sandbox":"`+sandbox+`"`) {
							t.Errorf("Resume ignored saved permissions: %s", params)
						}
					}
					if tt.resumeError != "" {
						return &liveDaemonError{Code: -32600, Message: tt.resumeError}
					}
					return json.RawMessage(`{"thread":{"id":"shared","cwd":"/workspace","status":{"type":"idle"}}}`)
				case "thread/settings/update":
					if tt.permission != "" && strings.Contains(string(params), `"sandboxPolicy"`) {
						if !strings.Contains(string(params), `"type":"workspaceWrite"`) ||
							!strings.Contains(string(params), `"approvalPolicy":"never"`) {
							t.Errorf("Invalid permissions update: %s", params)
						}
					} else if !strings.Contains(string(params), `"effort":"high"`) {
						t.Errorf("Missing selected reasoning effort: %s", params)
					}
					return json.RawMessage(`{}`)
				case "thread/queue/add":
					if !strings.Contains(string(params), `"clientUserMessageId":"wechat-1"`) ||
						!strings.Contains(string(params), `"text":"continue here"`) {
						t.Errorf("Queue did not get the original input: %s", params)
					}
					return json.RawMessage(`{"queuedSubmission":{"id":"queued","clientUserMessageId":"wechat-1"}}`)
				case "thread/queue/list":
					return json.RawMessage(`{"data":[{"id":"queued","clientUserMessageId":"wechat-1"}]}`)
				default:
					t.Errorf("Unexpected daemon method: %s", method)
					return nil
				}
			})
			a := &Agent{}
			result, err := a.queueSharedLive(context.Background(), rpc, "shared",
				core.SharedChatSettings{ReasoningEffort: "high", Permission: tt.permission},
				core.SharedLiveInput{ID: "wechat-1", Text: "continue here"})
			if (err != nil) != tt.wantError {
				t.Fatalf("queueSharedLive error = %v", err)
			}
			if !tt.wantError && (result.ThreadID != "shared" || result.Position != 1 || result.OtherWriter != tt.otherWriter) {
				t.Fatalf("Unexpected acknowledgement: %+v", result)
			}
			var gotCalls []string
			for len(calls) > 0 {
				gotCalls = append(gotCalls, <-calls)
			}
			if !slices.Equal(gotCalls, tt.wantCalls) {
				t.Fatalf("RPC order = %v, want %v", gotCalls, tt.wantCalls)
			}
		})
	}
}

func TestSharedLiveNewChatUsesItsSavedPermission(t *testing.T) {
	rpc := liveTestRPC(t, func(method string, params json.RawMessage) any {
		if method != "thread/start" || !strings.Contains(string(params), `"approvalPolicy":"never"`) ||
			!strings.Contains(string(params), `"sandbox":"read-only"`) || strings.Contains(string(params), `"permissions"`) {
			t.Errorf("Expected the explicit read-only preset to override the agent defaults, got %s %s", method, params)
		}
		if !strings.Contains(string(params), `"thread_unload_delay_secs":600`) {
			t.Errorf("New chat did not set a ten-minute idle timeout: %s", params)
		}
		return json.RawMessage(`{"thread":{"id":"created","cwd":"/workspace","status":{"type":"idle"}}}`)
	})
	a := &Agent{mode: "suggest", permissionProfile: "agent-default"}
	thread, err := a.loadSharedLiveThread(context.Background(), rpc, "",
		core.SharedChatSettings{WorkDir: "/workspace", Permission: core.SharedChatPermissionReadOnly})
	if err != nil || thread.ID != "created" {
		t.Fatalf("start thread = %+v, %v", thread, err)
	}
}

func TestSharedLiveWatchReleasesIdleSubscription(t *testing.T) {
	statuses := []string{"idle", "active", "active", "idle", "idle", "notLoaded", "active", "idle", "notLoaded"}
	wantSubscriptions := []string{"", "thread/resume", "", "thread/unsubscribe", "", "", "thread/resume", "thread/unsubscribe", ""}
	polls := make(chan time.Time, len(statuses)-1)
	for range cap(polls) {
		polls <- time.Time{}
	}

	var index int
	var subscriptions []string
	socket := &scriptedLiveSocket{serve: func(method string, params map[string]any) any {
		if params["threadId"] != "shared" {
			t.Fatalf("%s changed the thread: %v", method, params)
		}
		switch method {
		case "thread/turns/list", "thread/queue/list":
			return liveEmptyData
		case "thread/read":
			return liveThreadResponse("shared", statuses[index])
		case "thread/resume":
			subscriptions = append(subscriptions, method)
			return liveThreadResponse("shared", statuses[index])
		case "thread/unsubscribe":
			subscriptions = append(subscriptions, method)
			return map[string]any{"status": "unsubscribed"}
		default:
			t.Fatalf("Unexpected daemon method: %s", method)
			return nil
		}
	}}
	rpc := &liveDaemonRPC{ws: socket}
	a := &Agent{}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err := a.watchSharedLive(ctx, rpc, "shared", polls, func(snapshot core.SharedLiveSnapshot) bool {
		if snapshot.Status != statuses[index] {
			t.Fatalf("Poll %d status = %s, want %s", index, snapshot.Status, statuses[index])
		}
		want := wantSubscriptions[index]
		if (want == "" && len(subscriptions) != 0) || (want != "" && !slices.Equal(subscriptions, []string{want})) {
			t.Fatalf("Poll %d (%s) subscription actions = %v, want %q", index, snapshot.Status, subscriptions, want)
		}
		subscriptions = nil
		index++
		return index < len(statuses)
	})
	if err != nil || index != len(statuses) {
		t.Fatalf("Watch stopped after %d polls: %v", index, err)
	}
}

func TestUnloadedSnapshotDoesNotMisreportAnUnfinishedDesktopTurn(t *testing.T) {
	rpc := liveTestRPC(t, func(method string, _ json.RawMessage) any {
		switch method {
		case "thread/read":
			return json.RawMessage(`{"thread":{"id":"shared","status":{"type":"notLoaded"}}}`)
		case "thread/turns/list":
			return json.RawMessage(`{"data":[{"id":"running-elsewhere","status":"interrupted","startedAt":10,"completedAt":null},
				{"id":"really-interrupted","status":"interrupted","startedAt":1,"completedAt":8}]}`)
		case "thread/queue/list":
			return json.RawMessage(`{"data":[]}`)
		default:
			t.Errorf("Unexpected daemon method: %s", method)
			return nil
		}
	})
	snapshot, err := rpc.snapshot(context.Background(), "shared")
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.RecentTurns) != 2 || snapshot.RecentTurns[0].Status != "unverified" || snapshot.RecentTurns[1].Status != "interrupted" {
		t.Fatalf("Unexpected turns: %+v", snapshot.RecentTurns)
	}
}

func TestUnloadedSnapshotRefreshesRecordedProgressWithoutResuming(t *testing.T) {
	pages := 0
	rpc := liveTestRPC(t, func(method string, params json.RawMessage) any {
		switch method {
		case "thread/read":
			return json.RawMessage(`{"thread":{"id":"shared","status":{"type":"notLoaded"}}}`)
		case "thread/turns/list":
			return json.RawMessage(`{"data":[{"id":"desktop","status":"interrupted","startedAt":10,"completedAt":null}]}`)
		case "thread/queue/list":
			return json.RawMessage(`{"data":[{"id":"pending"}]}`)
		case "thread/items/list":
			if !strings.Contains(string(params), `"turnId":"desktop"`) {
				t.Errorf("Progress was read from the wrong turn: %s", params)
			}
			pages++
			if pages == 1 {
				return json.RawMessage(`{"data":[
					{"item":{"id":"comment","type":"agentMessage","phase":"commentary","text":"Inspecting the configuration"}},
					{"item":{"id":"command","type":"commandExecution","command":"private command"}}
				]}`)
			}
			return json.RawMessage(`{"data":[
				{"item":{"id":"reason","type":"reasoning","text":"private reasoning"}},
				{"item":{"id":"updated-comment","type":"agentMessage","phase":"commentary","text":"Verifying the service"}},
				{"item":{"id":"second-command","type":"commandExecution","command":"private command"}}
			]}`)
		default:
			t.Errorf("Unexpected daemon method: %s", method)
			return nil
		}
	})
	rpc.capture = &liveProgressCapture{threadID: "shared"}
	for i, want := range []core.SharedLiveProgress{
		{Commands: 1, Note: "Inspecting the configuration"},
		{Commands: 2, Note: "Verifying the service"},
		{Commands: 2, Note: "Verifying the service"},
	} {
		snapshot, err := rpc.snapshot(context.Background(), "shared")
		if err != nil || len(snapshot.RecentTurns) != 1 {
			t.Fatalf("poll %d: %+v, %v", i, snapshot, err)
		}
		got := snapshot.RecentTurns[0]
		if snapshot.Status != "notLoaded" || snapshot.Pending != 1 || got.Status != "unverified" || got.Progress != want {
			t.Fatalf("poll %d: %+v, want unverified progress %+v", i, got, want)
		}
	}
}

func TestLiveInsertTargetsOnlyTheCurrentNativeTurn(t *testing.T) {
	for status, wantErr := range map[string]error{"active": nil, "idle": core.ErrSharedLiveNoActiveTurn, "notLoaded": core.ErrSharedLiveTurnUnavailable} {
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
			if !errors.Is(err, wantErr) {
				t.Fatalf("Insertion error = %v, want %v", err, wantErr)
			}
		})
	}
}

func TestLiveInsertReportsColdThreadWithoutStartingIt(t *testing.T) {
	rpc := liveTestRPC(t, func(method string, _ json.RawMessage) any {
		switch method {
		case "thread/read":
			return json.RawMessage(`{"thread":{"id":"shared","status":{"type":"notLoaded"}}}`)
		case "thread/turns/list":
			return json.RawMessage(`{"data":[{"id":"finished","status":"completed","startedAt":1,"completedAt":8}]}`)
		default:
			t.Errorf("Insert tried to modify a saved thread with no active turn: %s", method)
			return nil
		}
	})
	if err := rpc.insert(context.Background(), "shared", core.SharedLiveInput{ID: "wechat-1", Text: "supplement", Insert: true}); !errors.Is(err, core.ErrSharedLiveNoActiveTurn) {
		t.Fatalf("cold thread refused insert with %v", err)
	}
}
