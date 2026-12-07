package core

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSharedLiveFeedbackCoalescesUpdatesAndRemindsDuringSilence(t *testing.T) {
	start := time.Unix(1000, 0)
	var feedback sharedLiveFeedback
	turn := SharedLiveTurn{ID: "running", Status: "inProgress"}
	check := func(delay, interval time.Duration, want bool) {
		t.Helper()
		if got := feedback.due(start.Add(delay), turn, interval); got != want {
			t.Fatalf("At %s with interval %s, due = %v, want %v", delay, interval, got, want)
		}
	}
	every := defaultSharedProgressInterval
	check(0, every, false)
	check(every-time.Second, every, false)
	check(every, every, true)
	check(2*every-time.Second, every, false)
	check(2*every, every, true)
	check(4*every, 0, false)
	check(4*every, 3*every, false)
	check(5*every, 3*every, true)
	turn.ID = "next"
	check(6*every, every, false)
	check(7*every, every, true)
}

func TestSharedLiveProgressDeltaKeepsOnlyNewCalls(t *testing.T) {
	reported := SharedLiveProgress{Commands: 4, Searches: 1, ExternalTools: 3, Note: "Checked files."}
	current := SharedLiveProgress{Commands: 6, Searches: 2, Edits: 1, ExternalTools: 1, Note: "Checked files."}
	if got, want := current.since(reported), (SharedLiveProgress{Commands: 2, Searches: 1, Edits: 1}); got != want {
		t.Fatalf("new activity = %+v, want %+v", got, want)
	}
	if got := reported.merge(current); got.ExternalTools != 3 {
		t.Fatalf("incomplete snapshots should preserve reported calls, got %+v", got)
	}
}

func TestUnverifiedTurnReportsRecordedActivityWithoutFalseHeartbeat(t *testing.T) {
	now := time.Unix(5000, 0)
	interval := 30 * time.Second
	var feedback sharedLiveFeedback
	turn := SharedLiveTurn{
		ID: "external", Status: "unverified", StartedAt: now.Add(-time.Hour),
		Progress: SharedLiveProgress{Commands: 1, Note: "Old stage"},
	}
	if _, ready := feedback.progressForUpdate(now, turn, interval, true, true); ready {
		t.Fatal("older activity was reported when joining an unverified turn")
	}
	if _, ready := feedback.progressForUpdate(now.Add(2*interval), turn, interval, true, true); ready {
		t.Fatal("no new activity was available")
	}
	turn.Progress = SharedLiveProgress{Commands: 2, Note: "Checking the install"}
	if progress, ready := feedback.progressForUpdate(now.Add(2*interval+time.Second), turn, interval, true, true); !ready || progress != turn.Progress {
		t.Fatalf("fresh public progress = %+v, ready = %v", progress, ready)
	}
	feedback.reported = turn.Progress
	feedback.baseline = SharedLiveProgress{}
	if _, ready := feedback.progressForUpdate(now.Add(4*interval), turn, interval, true, true); ready {
		t.Fatal("an unloaded turn should only report new recorded progress")
	}
	turn.Progress.Commands++
	if _, ready := feedback.progressForUpdate(now.Add(5*interval), turn, 0, true, true); ready {
		t.Fatal("progress was sent while reminders were disabled")
	}
}

func TestSharedLiveProgressHintIsSentOnce(t *testing.T) {
	store := filepath.Join(t.TempDir(), "sessions.json")
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &cujAgent{}, []Platform{p}, store, LangChinese)
	t.Cleanup(func() { _ = e.Stop() })
	w := &sharedLiveWatch{key: sharedLiveWatchKey{peer: "test:owner"}, platform: p}
	for _, progress := range []SharedLiveProgress{
		{Commands: 2, ExternalTools: 1, Note: "正在核对结果。"}, {},
	} {
		_, hint := e.sharedProgressSettings(w.key.peer)
		if !e.reportSharedLiveProgress(w, "ctx", "测试", progress, hint) {
			t.Fatal("failed to send progress")
		}
	}
	got := p.getSent()
	if len(got) != 2 || !strings.Contains(got[0], "运行 2 项命令，调用其他工具 1 次，正在核对结果") ||
		!strings.Contains(got[1], "Codex 仍在处理这一轮。") || strings.Count(strings.Join(got, "\n"), "/progress 60") != 1 {
		t.Fatalf("unexpected progress messages: %q", got)
	}
	reloaded := NewSessionManager(store)
	if meta := reloaded.GetUserMeta(w.key.peer); meta == nil || !meta.SharedProgressHintShown {
		t.Fatal("progress hint state was not saved")
	}
}

func TestSharedLiveProgressCapsUpdatesPerTurn(t *testing.T) {
	now := time.Unix(8000, 0)
	interval := defaultSharedProgressInterval
	var feedback sharedLiveFeedback
	turn := SharedLiveTurn{ID: "long-turn", Status: "inProgress", Progress: SharedLiveProgress{Commands: 1}}
	if _, ready := feedback.progressForUpdate(now, turn, interval, false, false); ready {
		t.Fatal("initial snapshot should not fire progress immediately")
	}
	for i := 1; i <= maxSharedProgressUpdatesPerTurn; i++ {
		turn.Progress.Commands++
		if _, ready := feedback.progressForUpdate(now.Add(time.Duration(i)*interval), turn, interval, false, true); !ready {
			t.Fatalf("update %d should be allowed", i)
		}
		feedback.sent++
	}
	turn.Progress.Commands++
	if _, ready := feedback.progressForUpdate(now.Add(time.Duration(maxSharedProgressUpdatesPerTurn+1)*interval), turn, interval, false, true); ready {
		t.Fatal("progress updates should stop after hitting per-turn cap")
	}
	nextTurn := SharedLiveTurn{ID: "next-turn", Status: "inProgress", Progress: SharedLiveProgress{Commands: 1}}
	if _, ready := feedback.progressForUpdate(now.Add(time.Duration(maxSharedProgressUpdatesPerTurn+2)*interval), nextTurn, interval, false, false); ready {
		t.Fatal("first snapshot of next turn should reset baseline without sending")
	}
	if _, ready := feedback.progressForUpdate(now.Add(time.Duration(maxSharedProgressUpdatesPerTurn+3)*interval), nextTurn, interval, false, true); !ready {
		t.Fatal("new turn should reset the per-turn progress cap")
	}
}

func TestSwitchChatResetsLiveWatchBaselineAndSkipsOldHistory(t *testing.T) {
	dir := t.TempDir()
	const threadID = "stale-thread"
	updates := make(chan SharedLiveSnapshot, 4)
	agent := &sharedLiveJourneyAgent{
		sharedJourneyAgent: &sharedJourneyAgent{
			dir: dir,
			chats: []SharedChat{
				{ID: threadID, Title: "Existing topic", WorkDir: dir},
			},
		},
		snapshots: map[string]SharedLiveSnapshot{
			threadID: {
				Status: "idle",
				RecentTurns: []SharedLiveTurn{
					{ID: "turn-old-2", Status: "completed"},
					{ID: "turn-old-1", Status: "completed"},
				},
			},
		},
		updates: map[string]chan SharedLiveSnapshot{threadID: updates},
	}
	p := &sharedJourneyPlatform{stubPlatformEngine{n: "test"}}
	store := filepath.Join(dir, "sessions.json")
	e := NewEngine("test", agent, []Platform{p}, store, LangChinese)
	t.Cleanup(func() { _ = e.Stop() })

	// Pre-populate a stale checkpoint with an old pending turn as if the user
	// had watched this chat earlier and left while desktop turns accumulated.
	staleWatch := &sharedLiveWatch{
		key:      sharedLiveWatchKey{peer: "test:owner", thread: threadID},
		userID:   "owner",
		platform: p,
	}
	e.saveSharedLiveCheckpoint(staleWatch, map[string]bool{"turn-old-0": true}, []sharedLiveCompletion{
		{ID: "turn-old-1", Status: "completed"},
	})

	send := func(text string) {
		e.ReceiveMessage(p, &Message{SessionKey: "test:owner", Platform: p.Name(), UserID: "owner", Content: text, ReplyCtx: "ctx"})
	}
	env := &cujEnv{t: t, engine: e, plat: &p.stubPlatformEngine}
	send("/switch_chat recent")
	env.waitFor("chat list", 2*time.Second, func() bool {
		return strings.Contains(strings.Join(p.getSent(), "\n"), "Existing topic")
	})
	send("1")
	env.waitFor("switch status", 2*time.Second, func() bool {
		return strings.Contains(strings.Join(p.getSent(), "\n"), "已切到")
	})

	// Push an updated snapshot with a new turn completed after switching.
	updates <- SharedLiveSnapshot{
		Status: "idle",
		RecentTurns: []SharedLiveTurn{
			{ID: "turn-fresh", Status: "completed"},
			{ID: "turn-old-2", Status: "completed"},
			{ID: "turn-old-1", Status: "completed"},
		},
	}
	env.waitFor("new turn delivered", 2*time.Second, func() bool {
		return strings.Contains(strings.Join(p.getSent(), "\n"), "Final reply for turn-fresh")
	})

	all := strings.Join(p.getSent(), "\n")
	for _, forbidden := range []string{"Final reply for turn-old-1", "Final reply for turn-old-2", "latest desktop turn"} {
		if strings.Contains(all, forbidden) {
			t.Fatalf("switch should not send prior history or stale pending turns (%q): %s", forbidden, all)
		}
	}
}
