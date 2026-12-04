package core

import (
	"testing"
	"time"
)

func TestSharedLiveFeedbackCoalescesUpdatesAndRemindsDuringSilence(t *testing.T) {
	start := time.Unix(1000, 0)
	var feedback sharedLiveFeedback
	turn := SharedLiveTurn{ID: "running", Status: "inProgress"}
	check := func(delay time.Duration, want MsgKey) {
		t.Helper()
		if got := feedback.next(start.Add(delay), turn); got != want {
			t.Fatalf("At %s got %q, want %q", delay, got, want)
		}
	}
	check(0, "")
	check(sharedLiveQuietInterval-time.Second, "")
	check(sharedLiveQuietInterval, MsgSharedLiveStillWorking)
	turn.Progress = SharedLiveProgress{Note: "Checked the workspace."}
	check(sharedLiveQuietInterval+10*time.Second, "")
	turn.Progress = SharedLiveProgress{Note: "Ran the test suite.", Commands: 1}
	check(sharedLiveQuietInterval+sharedLiveProgressInterval, MsgSharedLiveProgress)
	check(sharedLiveQuietInterval+2*sharedLiveProgressInterval, "")
	check(2*sharedLiveQuietInterval+sharedLiveProgressInterval, MsgSharedLiveStillWorking)
	turn.ID = "next"
	check(3*sharedLiveQuietInterval, "")
	check(3*sharedLiveQuietInterval+sharedLiveProgressInterval, MsgSharedLiveProgress)
}
