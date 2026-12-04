package core

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type bugReportPlatform struct {
	stubMediaPlatform
	sendErr error
}

func (*bugReportPlatform) AllowsSharedChats(userID string) bool { return userID == "owner" }

func (p *bugReportPlatform) SendFile(ctx context.Context, replyCtx any, file FileAttachment) error {
	if p.sendErr != nil {
		return p.sendErr
	}
	return p.stubMediaPlatform.SendFile(ctx, replyCtx, file)
}

func askForBugReport(e *Engine, p Platform, owner string) {
	e.ReceiveMessage(p, &Message{
		SessionKey: "weixin:dm:" + owner, Platform: p.Name(), UserID: owner, Content: "/bug_collect", ReplyCtx: "ctx",
	})
}

func readBugZIP(t *testing.T, data []byte) map[string]string {
	t.Helper()
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	files := make(map[string]string)
	for _, file := range z.File {
		r, err := file.Open()
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(r)
		_ = r.Close()
		if err != nil {
			t.Fatal(err)
		}
		files[file.Name] = string(body)
	}
	return files
}

func TestBugCollectSendsSanitizedLogToTheBoundWeChatOwner(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "cc-connect.log")
	now := time.Now().UTC().Truncate(time.Second)
	line := "time=" + now.Format(time.RFC3339) + " level=WARN "
	raw := strings.Repeat("x", bugLogBytes) + "\n" +
		"time=" + now.Add(-3*time.Hour).Format(time.RFC3339) + " level=WARN msg=\"weixin: getUpdates ret\" errcode=-853\n" +
		line + "msg=\"weixin: getUpdates ret\" project=unrelated errcode=-854\n" +
		line + "msg=\"private prompt FOX-SENSITIVE\" token=WECHAT-SECRET\n" +
		line + "msg=\"shared Codex message acknowledgement failed\" project=gray operation=queue error=\"Codex daemon thread/resume returned RPC error -32600\" cwd=\"/Users/secret-workspace\" user_id=PRIVATE-PEER\n" +
		line + "msg=\"shared Codex insert rejected\" project=gray operation=insert reason=turn_unavailable\n"
	if err := os.WriteFile(logPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}

	p := &bugReportPlatform{stubMediaPlatform: stubMediaPlatform{stubPlatformEngine: stubPlatformEngine{n: "weixin"}}}
	e := NewEngine("gray", &sharedJourneyAgent{}, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	e.SetBugLog(NewBugLog(logPath))
	e.sessions.switchToAgentSession("weixin:dm:owner", "PRIVATE-THREAD", "codex", "PRIVATE-TITLE", "/Users/secret-workspace", "PRIVATE-HOST")

	askForBugReport(e, p, "visitor")
	if len(p.files) != 0 || !strings.Contains(strings.Join(p.getSent(), "\n"), "account bound to this bot") {
		t.Fatal("unbound sender got diagnostic access")
	}
	askForBugReport(e, p, "owner")
	if len(p.files) != 1 || p.files[0].MimeType != "application/zip" || !strings.HasSuffix(p.files[0].FileName, ".zip") {
		t.Fatalf("expected one ZIP attachment, got %d", len(p.files))
	}
	packed := readBugZIP(t, p.files[0].Data)
	combined := packed["report.json"] + packed["events.jsonl"]
	for _, value := range []string{"FOX-SENSITIVE", "WECHAT-SECRET", "secret-workspace", "PRIVATE-", "-853", "-854"} {
		if strings.Contains(combined, value) {
			t.Errorf("unexpected private or irrelevant value %q in report", value)
		}
	}
	for _, value := range []string{"thread/resume", "-32600", "turn_unavailable", "shared Codex message acknowledgement failed"} {
		if !strings.Contains(packed["events.jsonl"], value) {
			t.Errorf("diagnostic value %q missing from events", value)
		}
	}
	var report bugReportSummary
	if err := json.Unmarshal([]byte(packed["report.json"]), &report); err != nil {
		t.Fatal(err)
	}
	if !report.LogAvailable || !report.ChatSelected || report.HostKind != "ssh" || report.EventCount != 3 ||
		report.LatestIssue == nil || report.LatestIssue.Reason != "turn_unavailable" {
		t.Fatalf("unexpected report summary: %+v", report)
	}
}

func TestBugCollectKeepsTheZIPWhenWeChatFileDeliveryFails(t *testing.T) {
	p := &bugReportPlatform{
		stubMediaPlatform: stubMediaPlatform{stubPlatformEngine: stubPlatformEngine{n: "weixin"}},
		sendErr:           errors.New("fixture upload rejected"),
	}
	e := NewEngine("gray", &sharedJourneyAgent{}, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	dataDir := t.TempDir()
	e.SetDataDir(dataDir)
	log := NewBugLog("")
	log.Write([]byte("time=" + time.Now().Format(time.RFC3339) + " level=WARN msg=\"weixin: getUpdates ret\" errcode=-14\n"))
	e.SetBugLog(log)

	askForBugReport(e, p, "owner")
	names, err := filepath.Glob(filepath.Join(dataDir, "diagnostics", "*.zip"))
	if err != nil || len(names) != 1 {
		t.Fatalf("saved ZIP files = %v, error = %v", names, err)
	}
	if !strings.Contains(strings.Join(p.getSent(), "\n"), names[0]) {
		t.Fatalf("fallback path missing from reply: %v", p.getSent())
	}
	b, err := os.ReadFile(names[0])
	if err != nil {
		t.Fatal(err)
	}
	if events := readBugZIP(t, b)["events.jsonl"]; !strings.Contains(events, "-14") {
		t.Fatalf("foreground warning missing: %q", events)
	}
}
