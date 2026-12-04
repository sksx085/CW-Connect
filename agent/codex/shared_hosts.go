package codex

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/chenhg5/cc-connect/core"
)

var (
	sharedHostID    = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,39}$`)
	sharedSSHTarget = regexp.MustCompile(`^(?:[A-Za-z0-9_.-]+@)?(?:[A-Za-z0-9][A-Za-z0-9_.-]*|\[[A-Fa-f0-9:]+\])$`)
)

type sharedSSHHost struct {
	target string
	config string
	codex  string
}

func parseSharedChatSocket(raw any) (string, error) {
	if raw == nil {
		return "", nil
	}
	socket, ok := raw.(string)
	if !ok || (socket != "" && (!path.IsAbs(socket) || strings.ContainsAny(socket, "\x00\r\n"))) {
		return "", fmt.Errorf("codex: shared_chat_socket must be an absolute Unix socket path")
	}
	return socket, nil
}

func (a *Agent) configureSharedHosts(raw any, localName string) error {
	if raw == nil {
		return nil
	}
	entries, ok := raw.(map[string]any)
	if !ok || !a.sharedChats {
		return fmt.Errorf("codex: shared_chat_hosts needs a table and shared_chat_workflow = true")
	}
	if len(entries) == 0 {
		return nil
	}
	ids := make([]string, 0, len(entries))
	for id := range entries {
		if id == "local" || !sharedHostID.MatchString(id) {
			return fmt.Errorf("codex: invalid shared_chat_hosts ID %q", id)
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	a.sharedHosts = []core.SharedChatHost{{Label: strings.TrimSpace(localName)}}
	a.sharedRemotes = make(map[string]*Agent, len(ids))
	for _, id := range ids {
		entry, ok := entries[id].(map[string]any)
		if !ok {
			return fmt.Errorf("codex: shared_chat_hosts.%s needs a table", id)
		}
		label, _ := entry["label"].(string)
		target, _ := entry["ssh"].(string)
		config, _ := entry["ssh_config"].(string)
		command, _ := entry["codex_cmd"].(string)
		label, command = strings.TrimSpace(label), strings.TrimSpace(command)
		if label == "" || len([]rune(label)) > 60 || strings.ContainsAny(label, "\r\n\x00") ||
			!sharedSSHTarget.MatchString(target) || strings.HasPrefix(target, "-") {
			return fmt.Errorf("codex: shared_chat_hosts.%s needs a label and an SSH alias or user@host", id)
		}
		if config != "" && (!filepath.IsAbs(config) || strings.ContainsAny(config, "\r\n\x00")) {
			return fmt.Errorf("codex: shared_chat_hosts.%s ssh_config needs an absolute path", id)
		}
		if command == "" {
			command = "codex"
		}
		if strings.HasPrefix(command, "-") || strings.ContainsAny(command, "\r\n\x00") {
			return fmt.Errorf("codex: shared_chat_hosts.%s has an invalid codex_cmd", id)
		}
		socket, err := parseSharedChatSocket(entry["shared_chat_socket"])
		if err != nil {
			return fmt.Errorf("shared_chat_hosts.%s: %w", id, err)
		}
		a.sharedHosts = append(a.sharedHosts, core.SharedChatHost{ID: id, Label: label})
		a.sharedRemotes[id] = &Agent{
			mode: "suggest", backend: "app_server", appServerURL: "stdio://", sharedChats: true,
			sharedLive: a.sharedLive, activeIdx: -1, requestUserInputTimeout: a.requestUserInputTimeout,
			sharedChatSocket: socket,
			sharedSSH:        &sharedSSHHost{target: target, config: config, codex: command},
		}
	}
	return nil
}

func (a *Agent) SharedChatHosts() []core.SharedChatHost {
	return append([]core.SharedChatHost(nil), a.sharedHosts...)
}

func (a *Agent) SharedChatHost(id string) (core.SharedChatAgent, bool) {
	if remote, ok := a.sharedRemotes[id]; ok {
		return remote, true
	}
	return nil, false
}

func (a *Agent) CheckSharedChatWorkspace(ctx context.Context, dir string) error {
	if !filepath.IsAbs(dir) || strings.ContainsRune(dir, 0) {
		return fmt.Errorf("Codex work directory must be an absolute path")
	}
	if a.sharedSSH != nil {
		return a.sharedSSH.command(ctx, "test -d "+shellQuote(dir)).Run()
	}
	fi, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("Codex work directory is not a directory")
	}
	return nil
}

func (h *sharedSSHHost) command(ctx context.Context, script string) *exec.Cmd {
	args := []string{
		"-T", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes",
		"-o", "ClearAllForwardings=yes", "-o", "ForwardAgent=no", "-o", "PermitLocalCommand=no",
		"-o", "ConnectTimeout=8", "-o", "ServerAliveInterval=30", "-o", "ServerAliveCountMax=2",
	}
	if h.config != "" {
		args = append(args, "-F", h.config)
	}
	return exec.CommandContext(ctx, "ssh", append(args, "--", h.target, script)...)
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

func appServerProcess(ctx context.Context, remote *sharedSSHHost, cli, dir string, args, env []string) (*exec.Cmd, error) {
	if remote != nil {
		var command strings.Builder
		if dir != "" {
			if !filepath.IsAbs(dir) || strings.ContainsRune(dir, 0) {
				return nil, fmt.Errorf("Codex remote work directory must be an absolute path")
			}
			command.WriteString("cd " + shellQuote(dir) + " && ")
		}
		command.WriteString("exec " + shellQuote(remote.codex))
		for _, arg := range args {
			command.WriteString(" " + shellQuote(arg))
		}
		return remote.command(ctx, command.String()), nil
	}
	bin, err := resolveCodexExecutable(cli)
	if err != nil {
		return nil, fmt.Errorf("resolve Codex CLI: %w", err)
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	cmd.Env = core.MergeEnv(os.Environ(), env)
	return cmd, nil
}
