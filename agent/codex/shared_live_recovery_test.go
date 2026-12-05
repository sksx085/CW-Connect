package codex

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

type scriptedLiveSocket struct {
	request map[string]any
	serve   func(string, map[string]any) any
}

func (*scriptedLiveSocket) SetReadDeadline(time.Time) error  { return nil }
func (*scriptedLiveSocket) SetWriteDeadline(time.Time) error { return nil }
func (s *scriptedLiveSocket) WriteJSON(value any) error {
	s.request = value.(map[string]any)
	return nil
}
func (s *scriptedLiveSocket) ReadMessage() (int, []byte, error) {
	result := s.serve(s.request["method"].(string), s.request["params"].(map[string]any))
	response := map[string]any{"id": s.request["id"]}
	switch result := result.(type) {
	case *liveDaemonError:
		response["error"] = map[string]any{"code": result.Code, "message": result.Message}
	case error:
		return 0, nil, result
	default:
		response["result"] = result
	}
	data, err := json.Marshal(response)
	return 1, data, err
}

func scriptedLiveDaemon(serve func(string, map[string]any) any, restart func()) liveDaemonRecovery {
	return liveDaemonRecovery{
		connect: func(_ context.Context, use func(*liveDaemonRPC) error) error {
			return use(&liveDaemonRPC{ws: &scriptedLiveSocket{serve: serve}})
		},
		prepareRestart: func(context.Context) (liveDaemonRestart, error) {
			return func(context.Context, func(context.Context) error) error {
				restart()
				return nil
			}, nil
		},
	}
}

func liveThreadResponse(id, status string) map[string]any {
	return map[string]any{"thread": map[string]any{
		"id": id, "cwd": "/workspace", "status": map[string]any{"type": status},
	}}
}

var liveEmptyData = json.RawMessage(`{"data":[]}`)

func TestSharedLiveOtherWriterCacheAvoidsRepeatedResume(t *testing.T) {
	const conflict = "thread-store conflict: thread fixture already has an active writer"
	status := "notLoaded"
	resumes, adds := 0, 0
	daemon := scriptedLiveDaemon(func(method string, params map[string]any) any {
		switch method {
		case "thread/read":
			return liveThreadResponse("fixture", status)
		case "thread/resume":
			resumes++
			return &liveDaemonError{Code: -32600, Message: conflict}
		case "thread/queue/add":
			adds++
			return map[string]any{"queuedSubmission": liveQueuedSubmission{ID: "queued", ClientID: params["clientUserMessageId"].(string)}}
		case "thread/queue/list":
			return liveEmptyData
		default:
			t.Fatalf("unexpected method %s", method)
			return nil
		}
	}, func() { t.Fatal("a writer conflict must not restart the daemon") })
	a := &Agent{}
	step := func(permission core.SharedChatPermission, wantResumes, wantAdds int, wantOtherWriter bool) {
		t.Helper()
		result, err := a.submitSharedLive(context.Background(), "fixture", core.SharedChatSettings{Permission: permission},
			core.SharedLiveInput{ID: "fixture-input", Text: "continue"}, daemon)
		if (permission == "" && err != nil) || (permission != "" && !errors.Is(err, core.ErrSharedLiveOtherWriter)) {
			t.Fatalf("unexpected submission result: %+v, %v", result, err)
		}
		if result.OtherWriter != wantOtherWriter || resumes != wantResumes || adds != wantAdds {
			t.Fatalf("other writer %v, %d resumes, %d adds; wanted %v, %d, %d", result.OtherWriter, resumes, adds,
				wantOtherWriter, wantResumes, wantAdds)
		}
	}
	step("", 1, 1, true)
	step("", 1, 2, true)
	step(core.SharedChatPermissionReadOnly, 2, 2, true)
	a.otherWriterUntil["fixture"] = time.Now().Add(-time.Second)
	step("", 3, 3, true)
	status = "idle"
	step("", 3, 4, false)
	status = "notLoaded"
	step("", 4, 5, true)
}

func TestSharedLiveDaemonRecoveryRetriesReadAndThrottles(t *testing.T) {
	restarts, targetReads := 0, 0
	stalled := true
	daemon := scriptedLiveDaemon(func(method string, params map[string]any) any {
		switch method {
		case "thread/read":
			targetReads++
			if stalled {
				return os.ErrDeadlineExceeded
			}
			return liveThreadResponse("fixture", "notLoaded")
		case "thread/loaded/list", "thread/turns/list", "thread/queue/list":
			return liveEmptyData
		default:
			t.Fatalf("unexpected method %s", method)
			return nil
		}
	}, func() {
		restarts++
		stalled = false
	})
	a := &Agent{}
	snapshot, err := a.readSharedLive(context.Background(), "fixture", daemon)
	if err != nil || snapshot.Status != "notLoaded" || restarts != 1 || targetReads != 3 {
		t.Fatalf("unexpected result: %+v, %v, %d restarts, %d target reads", snapshot, err, restarts, targetReads)
	}
	stalled = true
	_, err = a.readSharedLive(context.Background(), "fixture", daemon)
	if !errors.Is(err, core.ErrSharedLiveDaemonStalled) || restarts != 1 || targetReads != 4 {
		t.Fatalf("cooldown did not stop recovery: %v, %d restarts, %d target reads", err, restarts, targetReads)
	}
}

func TestSharedLiveDaemonRecoveryProtectsLoadedTasks(t *testing.T) {
	var inspected []string
	daemon := scriptedLiveDaemon(func(method string, params map[string]any) any {
		switch method {
		case "thread/read":
			id := params["threadId"].(string)
			if id == "fixture" {
				return os.ErrDeadlineExceeded
			}
			inspected = append(inspected, id)
			status := "idle"
			if id == "working" {
				status = "active"
			}
			return liveThreadResponse(id, status)
		case "thread/loaded/list":
			if params["cursor"] == "next" {
				return json.RawMessage(`{"data":["working"]}`)
			}
			return json.RawMessage(`{"data":["idle"],"nextCursor":"next"}`)
		default:
			t.Fatalf("unexpected method %s", method)
			return nil
		}
	}, func() { t.Fatal("a busy daemon must not be restarted") })
	a := &Agent{}
	_, err := a.readSharedLive(context.Background(), "fixture", daemon)
	if !errors.Is(err, core.ErrSharedLiveDaemonStalled) || !slices.Equal(inspected, []string{"idle", "working"}) {
		t.Fatalf("restart was not deferred for loaded work: %v (inspected %v)", err, inspected)
	}
}

func TestSharedLiveDaemonRecoveryRequiresLocalManagedDaemon(t *testing.T) {
	for _, tc := range []struct {
		name, socket string
		remote       *sharedSSHHost
	}{
		{name: "remote", remote: &sharedSSHHost{target: "fixture"}},
		{name: "custom socket", socket: "/tmp/codex-fixture.sock"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &Agent{sharedSSH: tc.remote, sharedChatSocket: tc.socket}
			daemon := scriptedLiveDaemon(func(string, map[string]any) any { return os.ErrDeadlineExceeded }, nil)
			daemon.prepareRestart = func(context.Context) (liveDaemonRestart, error) {
				t.Fatal("must not inspect a PID for a remote or custom socket")
				return nil, nil
			}
			_, err := a.readSharedLive(context.Background(), "fixture", daemon)
			if !errors.Is(err, core.ErrSharedLiveDaemonStalled) {
				t.Fatalf("expected a stalled daemon error, got %v", err)
			}
		})
	}
}

func TestSharedLiveDaemonRecoveryRequiresAnInitializedProbe(t *testing.T) {
	a := &Agent{}
	attempt := 0
	daemon := scriptedLiveDaemon(func(string, map[string]any) any { return os.ErrDeadlineExceeded },
		func() { t.Fatal("a failure to initialize must not trigger a restart") })
	connect := daemon.connect
	daemon.connect = func(ctx context.Context, use func(*liveDaemonRPC) error) error {
		attempt++
		if attempt == 2 {
			return &liveDaemonReadError{method: "initialize", cause: os.ErrDeadlineExceeded}
		}
		return connect(ctx, use)
	}
	_, err := a.readSharedLive(context.Background(), "fixture", daemon)
	if !errors.Is(err, core.ErrSharedLiveDaemonStalled) || attempt != 2 {
		t.Fatalf("unexpected result after failed probe: %v, %d attempts", err, attempt)
	}
}

func TestSharedLiveDaemonRecoveryCoalescesConcurrentAttempts(t *testing.T) {
	a := &Agent{}
	stopping, release := make(chan struct{}), make(chan struct{})
	var healthy atomic.Bool
	daemon := scriptedLiveDaemon(func(method string, params map[string]any) any {
		switch method {
		case "thread/read":
			if !healthy.Load() {
				return os.ErrDeadlineExceeded
			}
			return liveThreadResponse("fixture", "idle")
		default:
			return liveEmptyData
		}
	}, func() {
		close(stopping)
		<-release
		healthy.Store(true)
	})
	defer close(release)
	done := make(chan error, 1)
	go func() {
		_, err := a.readSharedLive(context.Background(), "fixture", daemon)
		done <- err
	}()
	select {
	case <-stopping:
	case <-time.After(time.Second):
		t.Fatal("expected recovery to start")
	}
	_, err := a.readSharedLive(context.Background(), "fixture", daemon)
	if !errors.Is(err, core.ErrSharedLiveDaemonStalled) {
		t.Fatalf("expected in-flight recovery, got %v", err)
	}
	release <- struct{}{}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestSharedLiveQueueRecoveryReconcilesClientID(t *testing.T) {
	for _, tc := range []struct {
		name     string
		inQueue  bool
		inTurn   bool
		wantAdds int
	}{
		{name: "already queued", inQueue: true, wantAdds: 1},
		{name: "already dispatched", inTurn: true, wantAdds: 1},
		{name: "missing from the queue and history", wantAdds: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const id = "wechat-retry"
			adds, restarts := 0, 0
			stalled := true
			daemon := scriptedLiveDaemon(func(method string, params map[string]any) any {
				switch method {
				case "thread/read":
					return liveThreadResponse("fixture", "notLoaded")
				case "thread/resume":
					return &liveDaemonError{Code: -32600, Message: "already has an active writer"}
				case "thread/queue/add":
					adds++
					if params["clientUserMessageId"] != id {
						t.Errorf("recovery changed the client ID: %v", params)
					}
					if stalled {
						return &net.OpError{Op: "read", Err: os.ErrDeadlineExceeded}
					}
					return map[string]any{"queuedSubmission": liveQueuedSubmission{ID: "queued", ClientID: id}}
				case "thread/queue/list":
					if stalled {
						return os.ErrDeadlineExceeded
					}
					if tc.inQueue || adds == 2 {
						return map[string]any{"data": []liveQueuedSubmission{{ID: "queued", ClientID: id}}}
					}
					return liveEmptyData
				case "thread/loaded/list":
					return liveEmptyData
				case "thread/turns/list":
					if tc.inTurn {
						return map[string]any{"data": []liveTurn{{ID: "accepted", Status: "completed", Items: []liveItem{{Type: "userMessage", ClientID: id}}}}}
					}
					return liveEmptyData
				default:
					t.Fatalf("unexpected method %s", method)
					return nil
				}
			}, func() {
				restarts++
				stalled = false
			})
			a := &Agent{}
			result, err := a.submitSharedLive(context.Background(), "fixture", core.SharedChatSettings{},
				core.SharedLiveInput{ID: id, Text: "original input"}, daemon)
			position := 1
			if tc.inTurn {
				position = 0
			}
			if err != nil || adds != tc.wantAdds || restarts != 1 || result.Position != position || !result.OtherWriter {
				t.Fatalf("unexpected reconciliation: %+v, %v; %d calls to queue/add and %d restarts", result, err, adds, restarts)
			}
		})
	}
}
