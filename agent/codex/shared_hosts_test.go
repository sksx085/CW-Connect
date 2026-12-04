package codex

import (
	"context"
	"slices"
	"strings"
	"testing"
)

func TestSharedSSHHostUsesOriginalDirectoryAndPinnedSSH(t *testing.T) {
	agent := &Agent{sharedChats: true}
	err := agent.configureSharedHosts(map[string]any{
		"mini": map[string]any{
			"label": "Mac mini", "ssh": "trusted-alias", "codex_cmd": "/opt/remote tools/codex",
			"shared_chat_socket": "/tmp/codex control.sock",
		},
	}, "MacBook")
	if err != nil {
		t.Fatal(err)
	}
	hosts := agent.SharedChatHosts()
	if len(hosts) != 2 || hosts[0].ID != "" || hosts[1].ID != "mini" {
		t.Fatalf("unexpected host menu: %+v", hosts)
	}
	target, ok := agent.SharedChatHost("mini")
	if !ok {
		t.Fatal("configured host was not found")
	}
	if socket := target.(*Agent).sharedChatSocket; socket != "/tmp/codex control.sock" {
		t.Fatalf("custom socket = %q", socket)
	}
	if _, ok := agent.SharedChatHost("unknown"); ok {
		t.Fatal("an unknown host must not fall back to the local agent")
	}
	cmd, err := appServerProcess(context.Background(), target.(*Agent).sharedSSH, "unused-local-cli",
		"/workspace/O'Brian", []string{"app-server", "-c", `model="name"`}, []string{"TOKEN=local-secret"})
	if err != nil {
		t.Fatal(err)
	}
	if cmd.Dir != "" || cmd.Env != nil || !slices.Contains(cmd.Args, "StrictHostKeyChecking=yes") ||
		!slices.Contains(cmd.Args, "ForwardAgent=no") || !slices.Contains(cmd.Args, "trusted-alias") {
		t.Fatalf("unexpected SSH process configuration: %+v", cmd.Args)
	}
	expected := `cd '/workspace/O'\''Brian' && exec '/opt/remote tools/codex' 'app-server' '-c' 'model="name"'`
	if remote := cmd.Args[len(cmd.Args)-1]; remote != expected || strings.Contains(remote, "TOKEN") {
		t.Fatalf("unexpected remote command: %s", remote)
	}
}

func TestSharedChatSocketRejectsNonAbsolutePaths(t *testing.T) {
	if _, err := parseSharedChatSocket("app-server.sock"); err == nil {
		t.Fatal("relative socket path accepted")
	}
}

func TestSharedSSHHostRejectsOptionLikeTargets(t *testing.T) {
	agent := &Agent{sharedChats: true}
	err := agent.configureSharedHosts(map[string]any{
		"mini": map[string]any{"label": "Mac mini", "ssh": "-oProxyCommand=local"},
	}, "")
	if err == nil {
		t.Fatal("an SSH option is not a host")
	}
}
