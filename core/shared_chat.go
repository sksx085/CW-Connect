package core

import (
	"context"
	"time"
)

// SharedChatPlatform identifies a private conversation allowed to access an
// account-wide chat catalog.
type SharedChatPlatform interface {
	AllowsSharedChats(userID string) bool
}

// SharedChatAgent reads and resumes the same native chats as another client.
type SharedChatAgent interface {
	SharedChatsEnabled() bool
	ListSharedChats(context.Context, SharedChatQuery) (SharedChatPage, error)
	ReadSharedHistory(context.Context, string, string, int) (SharedHistoryPage, error)
	StartSharedChat(context.Context, string, SharedChatSettings) (AgentSession, error)
}

type SharedChatSettings struct {
	Host, WorkDir, Model, ReasoningEffort string
	Permission                            SharedChatPermission
}

type SharedChatPermission string

const (
	SharedChatPermissionWorkspace SharedChatPermission = "workspace"
	SharedChatPermissionReadOnly  SharedChatPermission = "read-only"
)

// SharedChatHostRouter represents the configured hosts for a shared-chat agent.
// The empty ID is reserved for the local agent.
type SharedChatHostRouter interface {
	SharedChatHosts() []SharedChatHost
	SharedChatHost(string) (SharedChatAgent, bool)
}

type SharedChatHost struct {
	ID, Label string
}

type SharedChatWorkspaceChecker interface {
	CheckSharedChatWorkspace(context.Context, string) error
}

func sharedChatHost(agent SharedChatAgent, id string) (SharedChatAgent, bool) {
	if id == "" {
		return agent, agent != nil
	}
	if router, ok := agent.(SharedChatHostRouter); ok {
		return router.SharedChatHost(id)
	}
	return nil, false
}

// SharedChatReasoningCatalog reports the choices for the model that will
// actually run a shared conversation.
type SharedChatReasoningCatalog interface {
	SharedChatReasoning(context.Context, string) (SharedReasoningOptions, error)
}

type SharedReasoningOptions struct {
	Model   string
	Default string
	Efforts []string
}

type SharedChatQuery struct {
	WorkDir, Keyword, Cursor string
	Limit                    int
	Archived                 bool
}

type SharedChat struct {
	ID, Title, WorkDir string
	UpdatedAt          time.Time
	Archived           bool
	Live               *SharedLiveSnapshot
}

type SharedChatPage struct {
	Chats []SharedChat
	Next  string
}

type SharedHistoryPage struct {
	Entries []HistoryEntry
	Next    string
}

func sharedChatAgent(agent Agent, platform Platform, userID string) (SharedChatAgent, bool) {
	if p, ok := platform.(SharedChatPlatform); !ok || !p.AllowsSharedChats(userID) {
		return nil, false
	}
	a, ok := agent.(SharedChatAgent)
	return a, ok && a.SharedChatsEnabled()
}

func (e *Engine) commandDisabledFor(userID, command string) bool {
	e.userRolesMu.RLock()
	disabled, roles := e.disabledCmds, e.userRoles
	e.userRolesMu.RUnlock()
	if roles != nil {
		if role := roles.ResolveRole(userID); role != nil {
			disabled = role.DisabledCmds
		}
	}
	return disabled[command]
}
