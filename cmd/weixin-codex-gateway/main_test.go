package main

import (
	"encoding/pem"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestGatewayRequiresTLSAuthAndAnApprovedHost(t *testing.T) {
	ssh, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ssh.Close()
	go func() {
		conn, err := ssh.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = conn.Write([]byte("remote-banner"))
		_, _ = io.Copy(conn, conn)
	}()
	dir := t.TempDir()
	const token = "test-fixture-token-0123456789-abcdef"
	server := httptest.NewTLSServer(gatewayHandler(map[string]string{"mini": ssh.Addr().String()}, token))
	defer server.Close()
	ca := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	valid, invalid := filepath.Join(dir, "token"), filepath.Join(dir, "wrong")
	for path, value := range map[string]string{valid: token, invalid: strings.Repeat("w", 40)} {
		if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, scenario := range []struct{ id, credential, want string }{
		{"mini", invalid, "HTTP 401"},
		{"unknown", valid, "HTTP 404"},
	} {
		conn, err := dial(server.URL, scenario.id, scenario.credential, ca)
		if err == nil {
			conn.Close()
			t.Fatalf("unexpected access to %s", scenario.id)
		}
		if !strings.Contains(err.Error(), scenario.want) {
			t.Fatalf("wanted %s, got %v", scenario.want, err)
		}
	}
	if conn, err := dial(strings.Replace(server.URL, "https://", "http://", 1), "mini", valid, ca); err == nil {
		conn.Close()
		t.Fatal("plaintext gateway connection was accepted")
	}
	ws, err := dial(server.URL, "mini", valid, ca)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	_ = ws.SetReadDeadline(time.Now().Add(2 * time.Second))
	kind, data, err := ws.ReadMessage()
	if err != nil || kind != websocket.BinaryMessage || string(data) != "remote-banner" {
		t.Fatalf("unexpected SSH greeting: %d %q %v", kind, data, err)
	}
	if err := ws.WriteMessage(websocket.BinaryMessage, []byte("ssh-payload")); err != nil {
		t.Fatal(err)
	}
	_, data, err = ws.ReadMessage()
	if err != nil || string(data) != "ssh-payload" {
		t.Fatalf("SSH data did not round trip: %q %v", data, err)
	}
}
