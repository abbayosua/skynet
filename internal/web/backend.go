package web

import (
	"context"

	"github.com/abbayosua/skynet/internal/message"
	"github.com/abbayosua/skynet/internal/permission"
	"github.com/abbayosua/skynet/internal/session"
)

type Backend interface {
	Events(ctx context.Context) <-chan any
	GetSession(ctx context.Context, sessionID string) (session.Session, error)
	ListMessages(ctx context.Context, sessionID string) ([]message.Message, error)
	Run(ctx context.Context, sessionID, prompt string) error
	Cancel(sessionID string)
	IsSessionBusy(sessionID string) bool
	AgentReady() bool
	AgentModel() (provider, model string)
	WorkingDir() string
	PermissionGrant(permission.PermissionRequest)
	PermissionGrantPersistent(permission.PermissionRequest)
	PermissionDeny(permission.PermissionRequest)
}
