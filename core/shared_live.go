package core

import (
	"context"
	"errors"
	"time"
)

var ErrSharedLiveNoActiveTurn = errors.New("no active Codex turn")
var ErrSharedLiveOtherWriter = errors.New("another App Server owns the Codex thread")
var ErrSharedLiveTurnUnavailable = errors.New("current Codex turn unavailable on this App Server")
var ErrSharedAttachmentUpload = errors.New("could not save the attachments to the Codex workspace")
var ErrSharedLivePermissionDeferred = errors.New("Codex thread is not loaded on the shared App Server")
var ErrSharedLiveDaemonStalled = errors.New("Codex daemon is unresponsive for this thread")
var ErrSharedCodexCommandUnavailable = errors.New("this Codex App Server does not support the command")
var ErrSharedCodexCommandBusy = errors.New("the Codex thread is active or has queued work")

// SharedLiveChatAgent accesses the Codex thread and its native queue.
type SharedLiveChatAgent interface {
	SharedLiveEnabled() bool
	ReadSharedLive(context.Context, string) (SharedLiveSnapshot, error)
	WatchSharedLive(context.Context, string, func(SharedLiveSnapshot) bool) error
	SubmitSharedLive(context.Context, string, SharedChatSettings, SharedLiveInput) (SharedLiveSubmission, error)
	SetSharedLivePreferences(context.Context, string, SharedChatSettings, bool, bool) error
	SharedLiveReply(context.Context, string, string) (SharedLiveReply, error)
}

type SharedLivePermissionAgent interface {
	SetSharedLivePermission(context.Context, string, SharedChatPermission) error
}

type SharedGoalAgent interface {
	ReadSharedGoal(context.Context, string) (*SharedChatGoal, error)
	UpdateSharedGoal(context.Context, string, SharedChatSettings, SharedGoalUpdate) (SharedChatGoal, error)
	ClearSharedGoal(context.Context, string) (bool, error)
}

type SharedChatGoal struct {
	Objective   string `json:"objective"`
	Status      string `json:"status"`
	TokensUsed  int64  `json:"tokensUsed"`
	TokenBudget *int64 `json:"tokenBudget"`
}

type SharedGoalUpdate struct {
	Objective string
	Status    string
	Activate  bool
}

type SharedLiveMaintenanceAgent interface {
	RenameSharedChat(context.Context, string, string) error
	CompactSharedChat(context.Context, string, SharedChatSettings) error
}

// SharedLiveReplyContextRestorer restores an existing private message route
// for notifications after the bridge process has restarted.
type SharedLiveReplyContextRestorer interface {
	RestoreSharedLiveReplyCtx(sessionKey, userID string) (any, error)
}

type SharedLiveSnapshot struct {
	Status      string
	WaitingFor  []string
	Pending     int
	RecentTurns []SharedLiveTurn // newest first
}

type SharedLiveTurn struct {
	ID        string
	Status    string
	StartedAt time.Time
	Progress  SharedLiveProgress
}

type SharedLiveProgress struct {
	Commands, Searches, Edits, ExternalTools int
	Note                                     string
}

type SharedLiveReply struct {
	Text, Model, ReasoningEffort, WorkDir, HomeDir string
	Usage                                          *ContextUsage
	Progress                                       SharedLiveProgress
	Compacted                                      bool
}

type SharedLiveInput struct {
	ID, Text string
	Insert   bool
	Images   []ImageAttachment
	Files    []FileAttachment
}

type SharedLiveSubmission struct {
	ThreadID    string
	Position    int // one-based while queued, zero if dispatched, -1 if not known
	OtherWriter bool
}
