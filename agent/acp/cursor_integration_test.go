package acp

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestCursorCLI_ACPHandshake(t *testing.T) {
	init := initializeResult(false, false, false)
	init["authMethods"] = []any{map[string]string{"id": "cursor_login", "name": "Cursor Login"}}
	tr, srv, cancel := startACPScriptedServer(t, []any{init, struct{}{}, map[string]string{"sessionId": "cursor-test"}})
	defer cancel()
	s := newHandshakeTestSession(tr)
	if err := s.handshake("", "cursor_login"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"initialize", "authenticate", "session/new"}; !slices.Equal(srv.called(), want) {
		t.Fatalf("handshake methods = %v, want %v", srv.called(), want)
	}
	if id := s.CurrentSessionID(); id != "cursor-test" {
		t.Fatalf("session ID = %q", id)
	}
}

// The real CLI needs an authenticated local Cursor installation.
// Run with CC_CONNECT_RUN_CURSOR_INTEGRATION=1 go test ./agent/acp -run '^TestCursorCLI_ACPHandshakeLive$'.
func TestCursorCLI_ACPHandshakeLive(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode")
	}
	if os.Getenv("CC_CONNECT_RUN_CURSOR_INTEGRATION") != "1" {
		t.Skip("set CC_CONNECT_RUN_CURSOR_INTEGRATION=1 to test an authenticated local Cursor CLI")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("home dir:", err)
	}
	agentBin := filepath.Join(home, ".local/bin/agent")
	if _, err := os.Stat(agentBin); err != nil {
		t.Skip("Cursor agent not at", agentBin)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	s, err := newACPSession(ctx, acpSessionConfig{
		command:    agentBin,
		args:       []string{"acp"},
		workDir:    t.TempDir(),
		authMethod: "cursor_login",
	})
	if err != nil {
		t.Fatalf("handshake failed (is `agent login` done?): %v", err)
	}
	defer func() { _ = s.Close() }()

	if s.CurrentSessionID() == "" {
		t.Fatal("empty ACP session id after handshake")
	}
	t.Logf("ACP session id: %s", s.CurrentSessionID())
}
