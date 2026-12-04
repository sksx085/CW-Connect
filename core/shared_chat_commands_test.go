package core

import (
	"strings"
	"testing"
)

func TestSharedNowReadsTheSelection(t *testing.T) {
	const key = "test:owner"
	dir := t.TempDir()
	agent := &sharedJourneyAgent{dir: dir}
	p := &sharedJourneyPlatform{stubPlatformEngine{n: "test"}}
	e := NewEngine("test", agent, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	expectNow := func(want string) {
		t.Helper()
		count := len(p.getSent())
		e.ReceiveMessage(p, &Message{SessionKey: key, Platform: p.Name(), UserID: "owner", Content: "/now", ReplyCtx: "ctx"})
		got := p.getSent()[count:]
		if len(got) != 1 || !strings.Contains(got[0], want) {
			t.Fatalf("/now reply = %q, want %q", got, want)
		}
	}

	expectNow("Choose a Codex chat with /switch_chat.")
	if e.sessions.ActiveSessionID(key) != "" {
		t.Fatal("/now created an active session")
	}

	selected := e.sessions.newSharedChat(key, "", dir, "")
	expectNow("Current Codex chat · New chat, ready for your first message\nHost · Local host\nWorkspace · " + dir)
	if selected.GetAgentSessionID() != "" || e.sessions.ActiveSessionID(key) != selected.ID {
		t.Fatal("/now changed the selected workspace or started a native chat")
	}

	e.SetDisabledCommands([]string{"*"})
	expectNow("Command `/now` is disabled for this project.")
}
