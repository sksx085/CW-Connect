package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

const (
	sharedDaemonRestartTimeout = 9 * time.Second
	sharedDaemonStartTimeout   = 10 * time.Second
)

type managedDaemonProcess struct {
	started string
	command string
}

type managedDaemonIdentity struct {
	pid     int
	record  string
	process managedDaemonProcess
}

func (a *Agent) prepareSharedDaemonRestart(ctx context.Context) (liveDaemonRestart, error) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return nil, errors.New("managed daemon process verification is unavailable on this system")
	}
	cmd, err := a.sharedDaemonCommand(ctx, "daemon", "restart")
	if err != nil {
		return nil, err
	}
	home := getenvFromList(cmd.Env, "CODEX_HOME")
	if home == "" {
		userHome := getenvFromList(cmd.Env, "HOME")
		if userHome != "" {
			home = filepath.Join(userHome, ".codex")
		}
	}
	if !filepath.IsAbs(home) {
		return nil, errors.New("could not determine the managed daemon's Codex home")
	}
	pidFile := filepath.Join(home, "app-server-daemon", "daemon.pid")
	old, err := readManagedDaemonIdentity(ctx, pidFile)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, confirmIdle func(context.Context) error) error {
		return a.restartSharedDaemon(ctx, pidFile, old, confirmIdle)
	}, nil
}

func readManagedDaemonIdentity(ctx context.Context, pidFile string) (managedDaemonIdentity, error) {
	info, err := os.Lstat(pidFile)
	if err != nil {
		return managedDaemonIdentity{}, err
	}
	if !info.Mode().IsRegular() || info.Size() > 16<<10 {
		return managedDaemonIdentity{}, errors.New("invalid managed daemon PID file")
	}
	payload, err := os.ReadFile(pidFile)
	if err != nil {
		return managedDaemonIdentity{}, err
	}
	record := strings.TrimSpace(string(payload))
	var saved struct {
		PID             int `json:"pid"`
		ProcessIdentity struct {
			StartSeconds *int64 `json:"startSeconds"`
		} `json:"processIdentity"`
	}
	if err := json.Unmarshal(payload, &saved); err != nil {
		// Accept PID-only state from older managed daemons.
		saved.PID, _ = strconv.Atoi(record)
	}
	if saved.PID <= 1 || saved.PID == os.Getpid() {
		return managedDaemonIdentity{}, errors.New("invalid managed daemon PID record")
	}
	process, err := inspectDaemonProcess(ctx, saved.PID)
	if err != nil {
		return managedDaemonIdentity{}, err
	}
	fields := strings.Fields(process.command)
	if !slices.Contains(fields, "app-server") || !slices.Contains(fields, "--managed-daemon") {
		return managedDaemonIdentity{}, errors.New("PID does not identify a managed Codex app-server")
	}
	if when := saved.ProcessIdentity.StartSeconds; when != nil {
		started, err := time.Parse("Mon Jan 2 15:04:05 2006", process.started)
		if err != nil || started.Unix() != *when {
			return managedDaemonIdentity{}, errors.New("managed daemon PID has been reused")
		}
	}
	return managedDaemonIdentity{pid: saved.PID, record: record, process: process}, nil
}

func inspectDaemonProcess(ctx context.Context, pid int) (managedDaemonProcess, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/ps", "-ww", "-p", strconv.Itoa(pid), "-o", "uid=", "-o", "stat=", "-o", "lstart=", "-o", "command=")
	cmd.Env = core.MergeEnv(os.Environ(), []string{"LC_ALL=C", "TZ=UTC"})
	data, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 && len(data) == 0 && ctx.Err() == nil {
			return managedDaemonProcess{}, os.ErrProcessDone
		}
		return managedDaemonProcess{}, fmt.Errorf("inspect managed daemon process: %w", err)
	}
	fields := strings.Fields(string(data))
	if len(fields) < 8 || fields[0] != strconv.Itoa(os.Geteuid()) {
		return managedDaemonProcess{}, errors.New("could not verify the managed daemon process owner")
	}
	if strings.Contains(fields[1], "Z") {
		return managedDaemonProcess{}, os.ErrProcessDone
	}
	return managedDaemonProcess{started: strings.Join(fields[2:7], " "), command: strings.Join(fields[7:], " ")}, nil
}

func (a *Agent) restartSharedDaemon(ctx context.Context, pidFile string, old managedDaemonIdentity, confirmIdle func(context.Context) error) error {
	current, err := readManagedDaemonIdentity(ctx, pidFile)
	if err != nil {
		return err
	}
	if current != old {
		return errors.New("managed daemon changed during the idle check")
	}
	restartCtx, cancelRestart := context.WithTimeout(ctx, sharedDaemonRestartTimeout)
	err = a.runSharedDaemonCommand(restartCtx, "restart")
	timedOut := errors.Is(restartCtx.Err(), context.DeadlineExceeded)
	cancelRestart()
	if err == nil || !timedOut || ctx.Err() != nil {
		return err
	}

	// The CLI may have stopped the old process while waiting for a new one.
	// Native start is safe to call if the old process is gone.
	process, err := inspectDaemonProcess(ctx, old.pid)
	if errors.Is(err, os.ErrProcessDone) || (err == nil && process != old.process) {
		return a.startSharedDaemon(ctx)
	}
	if err != nil {
		return err
	}
	if err := confirmIdle(ctx); err != nil {
		return fmt.Errorf("daemon was not verified idle before a forced stop: %w", err)
	}
	current, err = readManagedDaemonIdentity(ctx, pidFile)
	if err != nil {
		return err
	}
	if current != old || ctx.Err() != nil {
		return errors.New("managed daemon changed or recovery ended before a forced stop")
	}
	handle, err := os.FindProcess(old.pid)
	if err != nil {
		return err
	}
	defer handle.Release()
	if err := handle.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return fmt.Errorf("force stop verified managed daemon: %w", err)
	}
	// Finish restoring the service even if the initiating request ends after
	// the verified process has been signalled.
	restoreCtx, cancelRestore := context.WithTimeout(context.WithoutCancel(ctx), sharedDaemonStartTimeout+2*time.Second)
	defer cancelRestore()
	exitCtx, cancelExit := context.WithTimeout(restoreCtx, 2*time.Second)
	defer cancelExit()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		process, err := inspectDaemonProcess(exitCtx, old.pid)
		if errors.Is(err, os.ErrProcessDone) || (err == nil && process != old.process) {
			return a.startSharedDaemon(restoreCtx)
		}
		if err != nil {
			return err
		}
		select {
		case <-exitCtx.Done():
			return fmt.Errorf("wait for managed daemon to exit: %w", exitCtx.Err())
		case <-ticker.C:
		}
	}
}

func (a *Agent) startSharedDaemon(ctx context.Context) error {
	startCtx, cancel := context.WithTimeout(ctx, sharedDaemonStartTimeout)
	defer cancel()
	return a.runSharedDaemonCommand(startCtx, "start")
}

func (a *Agent) runSharedDaemonCommand(ctx context.Context, action string) error {
	cmd, err := a.sharedDaemonCommand(ctx, "daemon", action)
	if err != nil {
		return err
	}
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("Codex daemon %s: %w", action, errors.Join(ctx.Err(), err))
	}
	return nil
}
