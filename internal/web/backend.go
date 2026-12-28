package web

import (
	"context"

	"github.com/abbayosua/skynet/internal/message"
	"github.com/abbayosua/skynet/internal/permission"
	"github.com/abbayosua/skynet/internal/scheduler"
	"github.com/abbayosua/skynet/internal/session"
)

type Backend interface {
	Events(ctx context.Context) <-chan any
	GetSession(ctx context.Context, sessionID string) (session.Session, error)
	ListSessions(ctx context.Context) ([]session.Session, error)
	CreateSession(ctx context.Context, title string) (session.Session, error)
	SelectSession(sessionID string)
	ListMessages(ctx context.Context, sessionID string) ([]message.Message, error)
	Run(ctx context.Context, sessionID, prompt string) error
	Cancel(sessionID string)
	IsSessionBusy(sessionID string) bool
	AgentReady() bool
	AgentModel() (provider, model string)
	ContextWindow() int64
	WorkingDir() string
	SetAutonomous(sessionID string, enabled bool) error
	AutonomousMode() bool
	Routines() ([]scheduler.Routine, map[string]scheduler.RoutineState, error)
	PermissionGrant(permission.PermissionRequest)
	PermissionGrantPersistent(permission.PermissionRequest)
	PermissionDeny(permission.PermissionRequest)
}
