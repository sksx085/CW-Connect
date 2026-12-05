package core

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

type sharedControlJourneyAgent struct {
	*sharedLiveJourneyAgent
	goal *SharedChatGoal
}

func (a *sharedControlJourneyAgent) ReadSharedGoal(_ context.Context, threadID string) (*SharedChatGoal, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if threadID != "existing" {
		return nil, errors.New("unexpected thread")
	}
	if a.goal == nil {
		return nil, nil
	}
	goal := *a.goal
	return &goal, nil
}

func (a *sharedControlJourneyAgent) UpdateSharedGoal(_ context.Context, threadID string, _ SharedChatSettings, update SharedGoalUpdate) (SharedChatGoal, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if threadID != "existing" {
		return SharedChatGoal{}, errors.New("unexpected thread")
	}
	if a.goal == nil {
		a.goal = &SharedChatGoal{}
	}
	a.goal.Status = update.Status
	if update.Objective != "" {
		a.goal.Objective = update.Objective
	}
	return *a.goal, nil
}

func (a *sharedControlJourneyAgent) ClearSharedGoal(_ context.Context, threadID string) (bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if threadID != "existing" {
		return false, errors.New("unexpected thread")
	}
	hadGoal := a.goal != nil
	a.goal = nil
	return hadGoal, nil
}

func (a *sharedControlJourneyAgent) RenameSharedChat(_ context.Context, threadID, name string) error {
	if threadID != "existing" || name != "新版标题" {
		return errors.New("unexpected rename")
	}
	return nil
}

func (a *sharedControlJourneyAgent) CompactSharedChat(_ context.Context, threadID string, _ SharedChatSettings) error {
	if threadID != "existing" {
		return errors.New("unexpected compaction thread")
	}
	a.updates[threadID] <- SharedLiveSnapshot{Status: "idle", RecentTurns: []SharedLiveTurn{{ID: "compacted", Status: "completed"}}}
	return nil
}

func (a *sharedControlJourneyAgent) SharedLiveReply(ctx context.Context, thread, turn string) (SharedLiveReply, error) {
	if thread == "existing" && turn == "compacted" {
		return SharedLiveReply{Compacted: true}, nil
	}
	return a.sharedLiveJourneyAgent.SharedLiveReply(ctx, thread, turn)
}

func testSharedNativeCodexCommands(t *testing.T) {
	const key, thread = "test:owner", "existing"
	dir := t.TempDir()
	agent := &sharedControlJourneyAgent{sharedLiveJourneyAgent: &sharedLiveJourneyAgent{
		sharedJourneyAgent: &sharedJourneyAgent{dir: dir, chats: []SharedChat{
			{ID: thread, Title: "原来的聊天", WorkDir: dir},
		}},
		snapshots: map[string]SharedLiveSnapshot{thread: {Status: "idle"}},
		updates:   map[string]chan SharedLiveSnapshot{thread: make(chan SharedLiveSnapshot, 1)},
	}}
	p := &sharedJourneyPlatform{stubPlatformEngine{n: "test"}}
	store := filepath.Join(dir, "sessions.json")
	e := NewEngine("test", agent, []Platform{p}, store, LangChinese)
	t.Cleanup(func() { _ = e.Stop() })
	send := func(content string, want ...string) {
		t.Helper()
		prior := len(p.getSent())
		e.ReceiveMessage(p, &Message{SessionKey: key, Platform: p.Name(), UserID: "owner", ReplyCtx: "ctx", Content: content})
		got := strings.Join(p.getSent()[prior:], "\n")
		for _, fragment := range want {
			if !strings.Contains(got, fragment) {
				t.Fatalf("after %q, wanted %q, got %q", content, fragment, got)
			}
		}
	}
	send("/codex", "Codex 常用命令", "`@goal`", "`/compact`", "`/resume`", "`@model`")
	send("/resume recent", "原来的聊天")
	send("1", "已切到")
	send("@goal", "还没有目标")
	objective := "降低启动耗时\n验收标准：现有测试通过"
	send("@goal\n"+objective, "Codex 目标 · 已激活", objective)
	send("/goal 新目标", "已有目标", objective)
	send("@goal pause", "已暂停", objective)
	send("@goal edit 新目标", "已暂停", "新目标")
	send("@goal resume", "已激活", "新目标")
	send("@rename 新版标题", "已改名为「新版标题」")
	send("/now", "当前 Codex 聊天 · 新版标题")
	if reloaded := NewSessionManager(store); reloaded.GetOrCreateActive(key).GetName() != "新版标题" {
		t.Fatal("the native chat name was not saved in the current session")
	}
	prior := len(p.getSent())
	send("@compact", "正在压缩上下文")
	env := &cujEnv{t: t, engine: e, plat: &p.stubPlatformEngine}
	checkpoint := e.sharedLiveCheckpointPath(sharedLiveWatchKey{peer: key, thread: thread})
	env.waitFor("the original chat reports and records that compaction finished", 2*time.Second, func() bool {
		got := p.getSent()[prior:]
		saved, err := readSharedLiveCheckpoint(checkpoint)
		return len(got) == 2 && strings.Contains(got[0], "正在压缩上下文") &&
			strings.Contains(got[1], "新版标题") && strings.Contains(got[1], "上下文压缩完成") &&
			err == nil && slices.Contains(saved.Seen, "compacted")
	})
	send("/goal clear", "目标已清除")
	send("@goal", "还没有目标")
	e.SetDisabledCommands([]string{"goal"})
	send("@goal", e.i18n.Tf(MsgCommandDisabled, "/goal"))
}
