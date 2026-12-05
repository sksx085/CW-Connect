package codex

import (
	"errors"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

func TestSharedCodexControlErrorsSurfaceVersionAndWriterConflicts(t *testing.T) {
	for _, tc := range []struct {
		rpc  *liveDaemonError
		want error
	}{
		{&liveDaemonError{Method: "thread/goal/get", Code: -32600, Message: "goals feature is disabled"}, core.ErrSharedCodexCommandUnavailable},
		{&liveDaemonError{Method: "thread/compact/start", Code: -32601}, core.ErrSharedCodexCommandUnavailable},
		{&liveDaemonError{Method: "thread/goal/set", Code: -32603, Message: "failed to record goal instruction: already has an active writer"}, core.ErrSharedLiveOtherWriter},
	} {
		if got := sharedCodexCommandError(tc.rpc); !errors.Is(got, tc.want) || !errors.Is(got, tc.rpc) {
			t.Errorf("sharedCodexCommandError(%v) = %v, want %v with the RPC error", tc.rpc, got, tc.want)
		}
	}
}
