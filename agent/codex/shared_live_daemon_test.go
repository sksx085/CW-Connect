//go:build darwin || linux

package codex

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

const managedDaemonFixtureEnv = "CW_CONNECT_TEST_MANAGED_DAEMON"

func TestSharedLiveManagedDaemonForcedRestart(t *testing.T) {
	home := t.TempDir()
	pidDir := filepath.Join(home, "app-server-daemon")
	if err := os.Mkdir(pidDir, 0o700); err != nil {
		t.Fatal(err)
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	baseArgs := []string{"-test.run=^TestSharedLiveManagedDaemonFixtureProcess$", "--"}
	old := exec.Command(binary, append(append([]string(nil), baseArgs...), "app-server", "--managed-daemon")...)
	old.Env = append(os.Environ(), managedDaemonFixtureEnv+"="+home)
	if err := old.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = old.Process.Kill()
		_ = old.Wait()
	})
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(home, "ready")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("mock managed daemon did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	record, err := json.Marshal(map[string]int{"pid": old.Process.Pid})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pidDir, "daemon.pid"), record, 0o600); err != nil {
		t.Fatal(err)
	}
	a := &Agent{cmd: binary, cliExtraArgs: baseArgs, codexHome: home,
		configEnv: []string{managedDaemonFixtureEnv + "=" + home}}
	ctx, cancel := context.WithTimeout(context.Background(), 19*time.Second)
	defer cancel()
	restart, err := a.prepareSharedDaemonRestart(ctx)
	if err != nil {
		t.Fatal(err)
	}
	probes := 0
	err = restart(ctx, func(context.Context) error {
		probes++
		_, err := inspectDaemonProcess(ctx, old.Process.Pid)
		return err // The old daemon still exists after the graceful attempt.
	})
	if err != nil || probes != 1 {
		t.Fatalf("failed to check and replace the stuck managed daemon: %v, checks=%d", err, probes)
	}
	if _, err := inspectDaemonProcess(ctx, old.Process.Pid); !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("the original test daemon is still live: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, "started")); err != nil {
		t.Fatalf("expected native daemon start after the verified force stop: %v", err)
	}
}

func TestSharedLiveManagedDaemonFixtureProcess(t *testing.T) {
	home := os.Getenv(managedDaemonFixtureEnv)
	if home == "" {
		return
	}
	switch os.Args[len(os.Args)-1] {
	case "--managed-daemon":
		signal.Ignore(syscall.SIGTERM)
		if err := os.WriteFile(filepath.Join(home, "ready"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
	case "restart":
		data, err := os.ReadFile(filepath.Join(home, "app-server-daemon", "daemon.pid"))
		if err != nil {
			t.Fatal(err)
		}
		var record struct {
			PID int `json:"pid"`
		}
		if err := json.Unmarshal(data, &record); err != nil || record.PID <= 1 {
			t.Fatalf("invalid test daemon PID: %v", err)
		}
		process, err := os.FindProcess(record.PID)
		if err != nil {
			t.Fatal(err)
		}
		defer process.Release()
		if err := process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
	case "start":
		if err := os.WriteFile(filepath.Join(home, "started"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatal("unexpected fixture command")
	}
}
