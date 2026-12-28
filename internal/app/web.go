package app

import (
	"context"
	"errors"
	"log/slog"

	"github.com/abbayosua/skynet/internal/message"
	"github.com/abbayosua/skynet/internal/permission"
	"github.com/abbayosua/skynet/internal/scheduler"
	"github.com/abbayosua/skynet/internal/session"
	"github.com/abbayosua/skynet/internal/web"
)

type webMirror interface {
	URL() string
	SetTarget(sessionID string)
	Close() error
}

// SelectSessionMsg asks the TUI to switch to another session. The web mirror
// uses it so session changes made in the browser are reflected in the TUI.
type SelectSessionMsg struct {
	SessionID string
}

type appWebBackend struct {
	app *App
}

func (b appWebBackend) Events(ctx context.Context) <-chan any {
	in := b.app.Events(ctx)
	out := make(chan any)
	go func() {
		defer close(out)
		for {
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-in:
				if !ok {
					return
				}
				select {
				case out <- ev.Payload:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return out
}

func (b appWebBackend) GetSession(ctx context.Context, sessionID string) (session.Session, error) {
	if b.app.Sessions == nil {
		return session.Session{}, errors.New("sessions service is not available")
	}
	return b.app.Sessions.Get(ctx, sessionID)
}

func (b appWebBackend) ListSessions(ctx context.Context) ([]session.Session, error) {
	if b.app.Sessions == nil {
		return nil, errors.New("sessions service is not available")
	}
	return b.app.Sessions.List(ctx)
}

func (b appWebBackend) CreateSession(ctx context.Context, title string) (session.Session, error) {
	if b.app.Sessions == nil {
		return session.Session{}, errors.New("sessions service is not available")
	}
	return b.app.Sessions.Create(ctx, title)
}

func (b appWebBackend) SelectSession(sessionID string) {
	b.app.SendEvent(SelectSessionMsg{SessionID: sessionID})
}

func (b appWebBackend) ListMessages(ctx context.Context, sessionID string) ([]message.Message, error) {
	if b.app.Messages == nil {
		return nil, errors.New("messages service is not available")
	}
	if err := b.app.Messages.FlushAll(ctx); err != nil {
		return nil, err
	}
	return b.app.Messages.List(ctx, sessionID)
}

func (b appWebBackend) Run(ctx context.Context, sessionID, prompt string) error {
	if b.app.AgentCoordinator == nil {
		return errors.New("agent coordinator is not initialized")
	}
	_, err := b.app.AgentCoordinator.Run(ctx, sessionID, prompt)
	return err
}

func (b appWebBackend) Cancel(sessionID string) {
	if b.app.AgentCoordinator != nil {
		b.app.AgentCoordinator.Cancel(sessionID)
	}
}

func (b appWebBackend) IsSessionBusy(sessionID string) bool {
	return b.app.AgentCoordinator != nil && b.app.AgentCoordinator.IsSessionBusy(sessionID)
}

func (b appWebBackend) AgentReady() bool {
	return b.app.AgentCoordinator != nil
}

func (b appWebBackend) AgentModel() (provider, model string) {
	if b.app.AgentCoordinator == nil {
		return "", ""
	}
	m := b.app.AgentCoordinator.Model()
	return m.ModelCfg.Provider, m.ModelCfg.Model
}

func (b appWebBackend) ContextWindow() int64 {
	if b.app.AgentCoordinator == nil {
		return 0
	}
	return b.app.AgentCoordinator.Model().CatwalkCfg.ContextWindow
}

func (b appWebBackend) WorkingDir() string {
	if b.app.config == nil {
		return ""
	}
	return b.app.config.WorkingDir()
}

func (b appWebBackend) SetAutonomous(sessionID string, enabled bool) error {
	if b.app.AgentCoordinator == nil {
		return errors.New("agent coordinator is not initialized")
	}
	return b.app.AgentCoordinator.SetAutonomous(sessionID, enabled)
}

func (b appWebBackend) AutonomousMode() bool {
	if b.app.AgentCoordinator == nil {
		return false
	}
	return b.app.AgentCoordinator.AutonomousMode()
}

func (b appWebBackend) Routines() ([]scheduler.Routine, map[string]scheduler.RoutineState, error) {
	if b.app.config == nil {
		return nil, nil, errors.New("config is not available")
	}
	routines, err := scheduler.LoadRoutines(b.app.config.WorkingDir())
	if err != nil {
		return nil, nil, err
	}
	dataDir := b.app.config.Config().Options.DataDirectory
	state, err := scheduler.LoadRoutineState(dataDir)
	if err != nil {
		return nil, nil, err
	}
	return routines, state, nil
}

func (b appWebBackend) PermissionGrant(perm permission.PermissionRequest) {
	b.app.Permissions.Grant(perm)
}

func (b appWebBackend) PermissionGrantPersistent(perm permission.PermissionRequest) {
	b.app.Permissions.GrantPersistent(perm)
}

func (b appWebBackend) PermissionDeny(perm permission.PermissionRequest) {
	b.app.Permissions.Deny(perm)
}

func (app *App) StartWebServer(port int, noToken bool) (string, error) {
	app.webMu.Lock()
	defer app.webMu.Unlock()

	if app.webServer != nil {
		return app.webServer.URL(), nil
	}
	if port <= 0 || port > 65535 {
		return "", errors.New("web port must be between 1 and 65535")
	}

	srv, err := web.Start(app.globalCtx, appWebBackend{app: app}, port, noToken)
	if err != nil {
		return "", err
	}
	app.webServer = srv
	slog.Info("Web mirror started", "port", port)
	return srv.URL(), nil
}

func (app *App) StopWebServer() {
	app.webMu.Lock()
	srv := app.webServer
	app.webServer = nil
	app.webMu.Unlock()

	if srv != nil {
		if err := srv.Close(); err != nil {
			slog.Warn("Failed to stop web mirror", "error", err)
		}
	}
}

func (app *App) RetargetWebServer(sessionID string) {
	app.webMu.Lock()
	srv := app.webServer
	app.webMu.Unlock()
	if srv != nil {
		srv.SetTarget(sessionID)
	}
}

func (app *App) WebServerActive() bool {
	app.webMu.Lock()
	defer app.webMu.Unlock()
	return app.webServer != nil
}
