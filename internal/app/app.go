// Package app wires together services, coordinates agents, and manages
// application lifecycle.
package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy"
	"charm.land/lipgloss/v2"
	"github.com/abbayosua/skynet/internal/agent"
	"github.com/abbayosua/skynet/internal/agent/notify"
	"github.com/abbayosua/skynet/internal/agent/tools/mcp"
	"github.com/abbayosua/skynet/internal/config"
	"github.com/abbayosua/skynet/internal/db"
	"github.com/abbayosua/skynet/internal/event"
	"github.com/abbayosua/skynet/internal/filetracker"
	"github.com/abbayosua/skynet/internal/format"
	"github.com/abbayosua/skynet/internal/history"
	"github.com/abbayosua/skynet/internal/log"
	"github.com/abbayosua/skynet/internal/lsp"
	"github.com/abbayosua/skynet/internal/message"
	"github.com/abbayosua/skynet/internal/permission"
	"github.com/abbayosua/skynet/internal/pubsub"
	"github.com/abbayosua/skynet/internal/scheduler"
	"github.com/abbayosua/skynet/internal/session"
	"github.com/abbayosua/skynet/internal/shell"
	"github.com/abbayosua/skynet/internal/skills"
	"github.com/abbayosua/skynet/internal/telegram"
	"github.com/abbayosua/skynet/internal/ui/anim"
	"github.com/abbayosua/skynet/internal/ui/styles"
	"github.com/abbayosua/skynet/internal/update"
	"github.com/abbayosua/skynet/internal/version"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/exp/charmtone"
	"github.com/charmbracelet/x/term"
)

// UpdateAvailableMsg is sent when a new version is available.
type UpdateAvailableMsg struct {
	CurrentVersion string
	LatestVersion  string
	IsDevelopment  bool
}

// SchedulerTickMsg is sent when a scheduler job fires a tick.
type SchedulerTickMsg struct {
	Name      string
	Prompt    string
	SessionID string
}

type App struct {
	Sessions    session.Service
	Messages    message.Service
	History     history.Service
	Permissions permission.Service
	FileTracker filetracker.Service

	AgentCoordinator agent.Coordinator

	LSPManager *lsp.Manager

	config *config.ConfigStore

	serviceEventsWG *sync.WaitGroup
	eventsCtx       context.Context
	events          *pubsub.Broker[tea.Msg]
	tuiWG           *sync.WaitGroup

	// global context and cleanup functions
	globalCtx          context.Context
	cleanupFuncs       []func(context.Context) error
	agentNotifications *pubsub.Broker[notify.Notification]

	telegramMu  sync.Mutex
	telegramBot *telegramSession

	webMu     sync.Mutex
	webServer webMirror

	Scheduler     *scheduler.Scheduler
	RoutineRunner *RoutineRunner
	tuiProgram    *tea.Program
}

// telegramSession holds an in-memory Telegram bot. The token is never
// persisted to disk. The bot follows the active session: sessionID points
// at whichever session is currently being mirrored.
type telegramSession struct {
	bot    *telegram.Bot
	ctx    context.Context
	cancel context.CancelFunc

	targetMu     sync.Mutex
	sessionID    string
	lastRetarget time.Time

	lastMu    sync.Mutex
	lastMsgID string
	last      string
	lastAt    time.Time

	// sendMu serialises outbound sends so a retarget cannot interleave
	// two sends to different sessions.
	sendMu sync.Mutex

	// Feature toggles, settable from the TUI via /verbose, /thinking,
	// /stream and /subagents.
	verbose   atomic.Bool
	thinking  atomic.Bool
	stream    atomic.Bool
	subagents atomic.Bool

	streamMu    sync.Mutex
	streamMsgID int64
	streamAt    time.Time
	streamLast  string
}

// target returns the session the bot is currently mirroring.
func (s *telegramSession) target() string {
	s.targetMu.Lock()
	defer s.targetMu.Unlock()
	return s.sessionID
}

// retargetedWithin reports whether the bot was rebound to a new session
// within the given duration.
func (s *telegramSession) retargetedWithin(d time.Duration) bool {
	s.targetMu.Lock()
	defer s.targetMu.Unlock()
	return !s.lastRetarget.IsZero() && time.Since(s.lastRetarget) < d
}

// setTarget rebinds the bot to a new session without dropping the
// underlying Telegram connection.
func (s *telegramSession) setTarget(sessionID string) {
	s.targetMu.Lock()
	s.sessionID = sessionID
	s.lastRetarget = time.Now()
	s.targetMu.Unlock()
	// A retarget invalidates the streaming status message.
	s.streamMu.Lock()
	s.streamMsgID = 0
	s.streamLast = ""
	s.streamMu.Unlock()
}

// send serialises an outbound message through the bot.
func (s *telegramSession) send(text string) error {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	return s.bot.SendMessage(text)
}

// streamUpdate mirrors a streaming delta into a single status message,
// editing it in place at most once every 2 seconds. Only active when the
// user enabled /stream.
func (s *telegramSession) streamUpdate(text string) {
	if !s.stream.Load() {
		return
	}
	if strings.TrimSpace(text) == "" {
		return
	}
	s.streamMu.Lock()
	defer s.streamMu.Unlock()
	if text == s.streamLast {
		return
	}
	if s.streamMsgID != 0 && time.Since(s.streamAt) < 2*time.Second {
		return
	}
	s.streamAt = time.Now()
	s.streamLast = text
	short := text
	if len(short) > 3500 {
		short = short[len(short)-3500:]
	}
	if s.streamMsgID == 0 {
		if id, err := s.bot.SendMessageReturningID(short); err == nil {
			s.streamMsgID = id
		}
		return
	}
	_ = s.bot.EditMessage(s.bot.ChatID(), s.streamMsgID, telegram.RenderHTML(short), "HTML")
}

// setLast records the last mirrored message for de-duplication. Two paths
// (message pubsub and activity notifications) may fire for the same turn;
// within a short window identical text is suppressed. A later turn with
// identical text is still delivered.
func (s *telegramSession) setLast(msgID, text string) bool {
	s.lastMu.Lock()
	defer s.lastMu.Unlock()
	if msgID != "" && msgID == s.lastMsgID {
		return false
	}
	if text == s.last && time.Since(s.lastAt) < 5*time.Second {
		return false
	}
	s.lastMsgID = msgID
	s.last = text
	s.lastAt = time.Now()
	return true
}

// New initializes a new application instance.
func New(ctx context.Context, conn *sql.DB, store *config.ConfigStore) (*App, error) {
	q := db.New(conn)
	sessions := session.NewService(q, conn)
	messages := message.NewService(q)
	files := history.NewService(q, conn)
	cfg := store.Config()
	skipPermissionsRequests := store.Overrides().SkipPermissionRequests
	var allowedTools []string
	if cfg.Permissions != nil && cfg.Permissions.AllowedTools != nil {
		allowedTools = cfg.Permissions.AllowedTools
	}

	app := &App{
		Sessions:    sessions,
		Messages:    messages,
		History:     files,
		Permissions: permission.NewPermissionService(store.WorkingDir(), skipPermissionsRequests, allowedTools),
		FileTracker: filetracker.NewService(q),
		LSPManager:  lsp.NewManager(store),

		globalCtx: ctx,

		config: store,

		events:             pubsub.NewBroker[tea.Msg](),
		serviceEventsWG:    &sync.WaitGroup{},
		tuiWG:              &sync.WaitGroup{},
		agentNotifications: pubsub.NewBroker[notify.Notification](),
	}

	app.setupEvents()

	// Initialize scheduler engine (per-project).
	schedStore, err := scheduler.NewStore(filepath.Join(cfg.Options.DataDirectory, "scheduler"))
	if err != nil {
		return nil, fmt.Errorf("scheduler store: %w", err)
	}
	app.Scheduler = scheduler.NewScheduler(schedStore)
	app.Scheduler.SetTickHandler(func(job *scheduler.Job, prompt string) {
		app.events.Publish(pubsub.CreatedEvent, SchedulerTickMsg{
			Name:      job.Name,
			Prompt:    prompt,
			SessionID: job.SessionID,
		})
	})
	app.Scheduler.Start()

	// Autonomous routines: read .agents/routines.yaml from the project folder
	// and fire them only while Autonomous Mode is on.
	app.RoutineRunner = NewRoutineRunner(
		func() routineAgent {
			if app.AgentCoordinator == nil {
				return nil
			}
			return app.AgentCoordinator
		},
		store.WorkingDir(),
		cfg.Options.DataDirectory,
	)
	app.RoutineRunner.Start(ctx)

	// Check for updates in the background.
	go app.checkForUpdates(ctx)

	go mcp.Initialize(ctx, app.Permissions, store)

	// Release the shared database connection on shutdown. The pool
	// closes the underlying *sql.DB when the last reference is released.
	dataDir := cfg.Options.DataDirectory
	app.cleanupFuncs = append(
		app.cleanupFuncs,
		func(context.Context) error { return db.Release(dataDir) },
		func(ctx context.Context) error { return mcp.Close(ctx) },
		func(context.Context) error {
			if app.RoutineRunner != nil {
				app.RoutineRunner.Stop()
			}
			return nil
		},
	)

	// TODO: remove the concept of agent config, most likely.
	if !cfg.IsConfigured() {
		slog.Warn("No agent configuration found")
		return app, nil
	}
	if err := app.InitCoderAgent(ctx); err != nil {
		return nil, fmt.Errorf("failed to initialize coder agent: %w", err)
	}

	// Set up callback for LSP state updates.
	app.LSPManager.SetCallback(func(name string, client *lsp.Client) {
		if client == nil {
			updateLSPState(name, lsp.StateUnstarted, nil, nil, 0)
			return
		}
		client.SetDiagnosticsCallback(updateLSPDiagnostics)
		updateLSPState(name, client.GetServerState(), nil, client, 0)
	})
	go app.LSPManager.TrackConfigured()

	return app, nil
}

// Config returns the pure-data configuration.
func (app *App) Config() *config.Config {
	return app.config.Config()
}

// Store returns the config store.
func (app *App) Store() *config.ConfigStore {
	return app.config
}

// Events returns a per-caller subscription channel for application events.
// Each caller receives its own channel; all callers receive every event.
func (app *App) Events(ctx context.Context) <-chan pubsub.Event[tea.Msg] {
	return app.events.Subscribe(ctx)
}

// SendEvent publishes a message to all event subscribers.
func (app *App) SendEvent(msg tea.Msg) {
	app.events.Publish(pubsub.UpdatedEvent, msg)
}

// mirrorMessagesToTelegram subscribes to message events and forwards
// assistant (AI) messages belonging to the bot's current session.
func (app *App) mirrorMessagesToTelegram(ctx context.Context, sess *telegramSession) {
	sub := app.Messages.Subscribe(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case evt, ok := <-sub:
			if !ok {
				return
			}
			if evt.Type != pubsub.CreatedEvent && evt.Type != pubsub.UpdatedEvent {
				continue
			}
			msg := evt.Payload
			target := sess.target()
			prefix := ""
			if msg.SessionID != target {
				child := false
				if sess.subagents.Load() && app.Sessions != nil {
					if s, err := app.Sessions.Get(ctx, msg.SessionID); err == nil && s.ParentSessionID == target {
						child = true
					}
				}
				switch {
				case child:
					prefix = "↳ "
				case sess.retargetedWithin(2 * time.Second):
					// Session switched while a turn was streaming; tag the
					// late message so the user knows which session it is.
					prefix = "[" + shortSessionID(msg.SessionID) + "] "
				default:
					continue
				}
			}
			if msg.Role != message.Assistant {
				continue
			}
			if !msg.IsFinished() {
				continue
			}
			if msg.IsSummaryMessage {
				continue
			}
			text := msg.AllText()
			if text == "" {
				continue
			}
			if !sess.setLast(msg.ID, text) {
				continue
			}

			full := prefix + fullTelegramText(text)
			if err := sess.send(full); err != nil {
				slog.Warn("Telegram: failed to send message mirror", "error", err)
			} else {
				slog.Debug("Telegram: sent message mirror", "session_id", msg.SessionID, "msg_id", msg.ID, "len", len(text))
			}

			// Mirror any image attachments (diffs/screenshots) as photos.
			for _, part := range msg.Parts {
				bc, ok := part.(message.BinaryContent)
				if !ok || len(bc.Data) == 0 || !strings.HasPrefix(bc.MIMEType, "image/") {
					continue
				}
				name := filepath.Base(bc.Path)
				if name == "" || name == "." {
					name = "image.png"
				}
				if err := sess.bot.SendPhoto(bc.Data, name); err != nil {
					slog.Warn("Telegram: failed to send image", "error", err)
				}
			}
		}
	}
}

// mirrorActivityToTelegram subscribes to agent activity notifications for
// the bot's current session and sends activity updates to Telegram. Updates
// are rate-limited to at most one message per 3 seconds and only sent when
// the activity changes.
func (app *App) mirrorActivityToTelegram(ctx context.Context, sess *telegramSession) {
	sub := app.agentNotifications.Subscribe(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case evt, ok := <-sub:
			if !ok {
				return
			}
			n := evt.Payload
			if n.SessionID != sess.target() {
				continue
			}
			switch n.Type {
			case notify.TypeActivityUpdate:
				if n.Activity == "" {
					continue
				}
				if err := sess.bot.SendChatAction(sess.bot.ChatID(), "typing"); err != nil {
					slog.Debug("Telegram: sendChatAction failed", "error", err)
				}

			case notify.TypeAgentResponded:
				// Send the final assistant response to Telegram.
				// This is a more reliable delivery path than the
				// message pubsub (mirrorMessagesToTelegram) which
				// can drop events under channel contention.
				if n.Activity == "" || !sess.setLast("", n.Activity) {
					continue
				}
				// Streaming is done; the transient status message is no
				// longer needed.
				sess.streamMu.Lock()
				sess.streamMsgID = 0
				sess.streamLast = ""
				sess.streamMu.Unlock()

				if err := sess.send("🤖 " + n.Activity); err != nil {
					slog.Warn("Telegram: failed to send final response", "error", err)
				} else {
					slog.Debug("Telegram: sent final response from activity mirror", "len", len(n.Activity))
				}

			case notify.TypeAgentError:
				if n.Activity == "" {
					continue
				}
				if err := sess.send("⚠️ " + n.Activity); err != nil {
					slog.Warn("Telegram: failed to send error notice", "error", err)
				}

			case notify.TypeToolError:
				if n.Activity == "" {
					continue
				}
				if err := sess.send(n.Activity); err != nil {
					slog.Warn("Telegram: failed to send tool error", "error", err)
				}

			case notify.TypeToolOutput:
				// Only mirrored when the user enabled /verbose.
				if !sess.verbose.Load() || n.Activity == "" {
					continue
				}
				if err := sess.send(n.Activity); err != nil {
					slog.Warn("Telegram: failed to send tool output", "error", err)
				}

			case notify.TypeReasoning:
				// Only mirrored when the user enabled /thinking.
				if !sess.thinking.Load() || n.Activity == "" {
					continue
				}
				if err := sess.send("🧠 " + n.Activity); err != nil {
					slog.Warn("Telegram: failed to send reasoning", "error", err)
				}

			case notify.TypeStreamDelta:
				// Only mirrored when the user enabled /stream.
				if n.Activity == "" {
					continue
				}
				sess.streamUpdate(n.Activity)

			case notify.TypeReAuthenticate:
				msg := "🔐 Re-authentication required"
				if n.ProviderID != "" {
					msg += " (provider: " + n.ProviderID + ")"
				}
				msg += "\nRun `skynet auth " + n.ProviderID + "` to re-authenticate."
				if err := sess.send(msg); err != nil {
					slog.Warn("Telegram: failed to send re-auth notice", "error", err)
				}
			}
		}
	}
}

// mirrorTodosToTelegram mirrors session todo/progress updates to Telegram.
// Only top-level progress changes are sent (deduplicated by content).
func (app *App) mirrorTodosToTelegram(ctx context.Context, sess *telegramSession) {
	if app.Sessions == nil {
		return
	}
	sub := app.Sessions.Subscribe(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case evt, ok := <-sub:
			if !ok {
				return
			}
			s := evt.Payload
			if s.ID != sess.target() || len(s.Todos) == 0 {
				continue
			}
			text := formatTodos(s.Todos)
			if text == "" || !sess.setLast("todos:"+s.ID, text) {
				continue
			}
			if err := sess.send(text); err != nil {
				slog.Warn("Telegram: failed to send todo update", "error", err)
			}
		}
	}
}

// formatTodos renders a session's todos as a compact checklist.
func formatTodos(todos []session.Todo) string {
	var b strings.Builder
	b.WriteString("📝 Progress:\n")
	for _, t := range todos {
		var mark string
		switch t.Status {
		case session.TodoStatusCompleted:
			mark = "✅"
		case session.TodoStatusInProgress:
			mark = "▶"
		default:
			mark = "⬜"
		}
		content := t.Content
		if t.Status == session.TodoStatusInProgress && t.ActiveForm != "" {
			content = t.ActiveForm
		}
		fmt.Fprintf(&b, "%s %s\n", mark, content)
	}
	return strings.TrimRight(b.String(), "\n")
}
func fullTelegramText(text string) string {
	cleaned := strings.TrimSpace(text)
	if cleaned == "" {
		return "(no text output)"
	}
	return "🤖 " + cleaned
}

// shortSessionID returns a short, human-friendly session tag for prefixes.
func shortSessionID(id string) string {
	if len(id) <= 8 {
		return id
	}
	return id[:8]
}

// AgentNotifications returns the broker for agent notification events.
func (app *App) AgentNotifications() *pubsub.Broker[notify.Notification] {
	return app.agentNotifications
}

// StartTelegramBot creates and starts a Telegram bot for the given session.
// The last used token is remembered per project (text file, no sqlite) and
// the bot is claimed for this session so a second session must confirm a
// takeover instead of conflicting over getUpdates. Any existing bot is
// replaced.
func (app *App) StartTelegramBot(sessionID, token string) error {
	if sessionID == "" {
		return fmt.Errorf("no active session")
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return fmt.Errorf("token is empty")
	}

	app.telegramMu.Lock()
	if app.telegramBot != nil {
		app.telegramBot.cancel()
		app.telegramBot.bot.Stop()
	}
	ctx, cancel := context.WithCancel(app.globalCtx)
	bot := telegram.NewBot(token)
	bot.SetSessionID(sessionID)
	dataDir := ""
	if cfg := app.config.Config(); cfg != nil && cfg.Options != nil && cfg.Options.DataDirectory != "" {
		dataDir = cfg.Options.DataDirectory
		bot.SetDataDir(dataDir)
	}
	// Remember the last working token for this project and claim the bot
	// for this session. Verification already succeeded in the dialog, so
	// getMe here only resolves the username for the claim.
	telegram.SaveToken(dataDir, token)
	if bot.TestToken() {
		telegram.ClaimOwner(dataDir, telegram.Owner{Username: bot.Username(), SessionID: sessionID, PID: os.Getpid()})
	}
	sess := &telegramSession{bot: bot, ctx: ctx, cancel: cancel, sessionID: sessionID}
	app.telegramBot = sess
	tuiRunning := app.tuiProgram != nil
	app.telegramMu.Unlock()

	app.serviceEventsWG.Add(1)
	go func() {
		defer app.serviceEventsWG.Done()
		sess.bot.Start(ctx)
	}()

	// TUI→Telegram mirroring.
	go app.mirrorMessagesToTelegram(ctx, sess)

	// Agent activity → Telegram mirroring.
	go app.mirrorActivityToTelegram(ctx, sess)

	// Session todo/progress → Telegram mirroring.
	go app.mirrorTodosToTelegram(ctx, sess)

	// Telegram→TUI forwarding, when the TUI is already running.
	if tuiRunning {
		go app.forwardTelegramToTUI(ctx, sess)
	}

	slog.Info("Telegram bot started", "session_id", sessionID)
	return nil
}

// RetargetTelegramBot rebinds the running bot to the given session so it
// keeps mirroring after the user switches or creates a session. It is a
// no-op when no bot is running.
func (app *App) RetargetTelegramBot(sessionID string) {
	if sessionID == "" {
		return
	}
	app.telegramMu.Lock()
	sess := app.telegramBot
	app.telegramMu.Unlock()
	if sess != nil {
		sess.setTarget(sessionID)
	}
}

// StopTelegramBot stops the bot if it is bound to the given session.
func (app *App) StopTelegramBot(sessionID string) {
	app.telegramMu.Lock()
	sess := app.telegramBot
	if sess != nil && sess.target() == sessionID {
		app.telegramBot = nil
	}
	app.telegramMu.Unlock()

	if app.config != nil && app.config.Config() != nil && app.config.Config().Options != nil {
		telegram.ReleaseOwner(app.config.Config().Options.DataDirectory, sessionID)
	}

	if sess != nil && sess.target() == sessionID {
		sess.cancel()
		sess.bot.Stop()
	}
	slog.Info("Telegram bot stopped", "session_id", sessionID)
}

// SendTelegramMessage sends a text message to the session's Telegram chat.
func (app *App) SendTelegramMessage(ctx context.Context, sessionID, text string) error {
	app.telegramMu.Lock()
	sess := app.telegramBot
	app.telegramMu.Unlock()
	if sess == nil || sess.target() != sessionID {
		return fmt.Errorf("no telegram bot connected")
	}
	return sess.bot.SendMessage(text)
}

// TelegramBotActive reports whether the bot is bound to the given session.
func (app *App) TelegramBotActive(sessionID string) bool {
	app.telegramMu.Lock()
	sess := app.telegramBot
	app.telegramMu.Unlock()
	return sess != nil && sess.target() == sessionID
}

// TelegramSetVerbose enables/disables tool-output mirroring.
func (app *App) TelegramSetVerbose(sessionID string, on bool) bool {
	return app.telegramToggle(sessionID, func(s *telegramSession) { s.verbose.Store(on) })
}

// TelegramSetThinking enables/disables reasoning mirroring.
func (app *App) TelegramSetThinking(sessionID string, on bool) bool {
	return app.telegramToggle(sessionID, func(s *telegramSession) { s.thinking.Store(on) })
}

// TelegramSetStream enables/disables live streaming status edits.
func (app *App) TelegramSetStream(sessionID string, on bool) bool {
	return app.telegramToggle(sessionID, func(s *telegramSession) { s.stream.Store(on) })
}

// TelegramSetSubagents enables/disables mirroring child (sub-agent) sessions.
func (app *App) TelegramSetSubagents(sessionID string, on bool) bool {
	return app.telegramToggle(sessionID, func(s *telegramSession) { s.subagents.Store(on) })
}

func (app *App) telegramToggle(sessionID string, apply func(*telegramSession)) bool {
	app.telegramMu.Lock()
	sess := app.telegramBot
	app.telegramMu.Unlock()
	if sess == nil || sess.target() != sessionID {
		return false
	}
	apply(sess)
	return true
}

// SendTelegramMessageWithKeyboard sends a message with an inline keyboard.
func (app *App) SendTelegramMessageWithKeyboard(ctx context.Context, sessionID, text, _ string, keyboard any) error {
	app.telegramMu.Lock()
	sess := app.telegramBot
	app.telegramMu.Unlock()
	if sess == nil || sess.target() != sessionID {
		return fmt.Errorf("no telegram bot connected")
	}
	kb, ok := keyboard.(telegram.InlineKeyboardMarkup)
	if !ok {
		return fmt.Errorf("invalid keyboard type")
	}
	return sess.bot.SendMessageWithKeyboard(text, "", kb)
}

// resolveSession resolves which session to use for a non-interactive run
// If continueSessionID is set, it looks up that session by ID
// If useLast is set, it returns the most recently updated top-level session
// Otherwise, it creates a new session
func (app *App) resolveSession(ctx context.Context, continueSessionID string, useLast bool) (session.Session, error) {
	switch {
	case continueSessionID != "":
		if app.Sessions.IsAgentToolSession(continueSessionID) {
			return session.Session{}, fmt.Errorf("cannot continue an agent tool session: %s", continueSessionID)
		}
		sess, err := app.Sessions.Get(ctx, continueSessionID)
		if err != nil {
			return session.Session{}, fmt.Errorf("session not found: %s", continueSessionID)
		}
		if sess.ParentSessionID != "" {
			return session.Session{}, fmt.Errorf("cannot continue a child session: %s", continueSessionID)
		}
		return sess, nil

	case useLast:
		sess, err := app.Sessions.GetLast(ctx)
		if err != nil {
			return session.Session{}, fmt.Errorf("no sessions found to continue")
		}
		return sess, nil

	default:
		return app.Sessions.Create(ctx, agent.DefaultSessionName)
	}
}

// RunNonInteractive runs the application in non-interactive mode with the
// given prompt, printing to stdout.
func (app *App) RunNonInteractive(ctx context.Context, output io.Writer, prompt, largeModel, smallModel string, hideSpinner bool, continueSessionID string, useLast bool, autoCompactTokens int64) error {
	slog.Info("Running in non-interactive mode")

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	if largeModel != "" || smallModel != "" {
		if err := app.overrideModelsForNonInteractive(ctx, largeModel, smallModel); err != nil {
			return fmt.Errorf("failed to override models: %w", err)
		}
	}

	var (
		spinner   *format.Spinner
		stdoutTTY bool
		stderrTTY bool
		stdinTTY  bool
		progress  bool
	)

	if f, ok := output.(*os.File); ok {
		stdoutTTY = term.IsTerminal(f.Fd())
	}
	stderrTTY = term.IsTerminal(os.Stderr.Fd())
	stdinTTY = term.IsTerminal(os.Stdin.Fd())
	progress = app.config.Config().Options.Progress == nil || *app.config.Config().Options.Progress

	if !hideSpinner && stderrTTY {
		t := styles.ThemeForProvider(app.config.Config().Models[config.SelectedModelTypeLarge].Provider)

		// Detect background color to set the appropriate color for the
		// spinner's 'Generating...' text. Without this, that text would be
		// unreadable in light terminals.
		hasDarkBG := true
		if f, ok := output.(*os.File); ok && stdinTTY && stdoutTTY {
			hasDarkBG = lipgloss.HasDarkBackground(os.Stdin, f)
		}
		defaultFG := lipgloss.LightDark(hasDarkBG)(charmtone.Pepper, t.WorkingLabelColor)

		spinner = format.NewSpinner(ctx, cancel, anim.Settings{
			Size:        10,
			Label:       "Generating",
			LabelColor:  defaultFG,
			GradColorA:  t.WorkingGradFromColor,
			GradColorB:  t.WorkingGradToColor,
			CycleColors: true,
		})
		spinner.Start()
	}

	// Helper function to stop spinner once.
	stopSpinner := func() {
		if !hideSpinner && spinner != nil {
			spinner.Stop()
			spinner = nil
		}
	}

	// Wait for MCP initialization to complete before reading MCP tools.
	if err := mcp.WaitForInit(ctx); err != nil {
		return fmt.Errorf("failed to wait for MCP initialization: %w", err)
	}

	// force update of agent models before running so mcp tools are loaded
	app.AgentCoordinator.UpdateModels(ctx)

	defer stopSpinner()

	sess, err := app.resolveSession(ctx, continueSessionID, useLast)
	if err != nil {
		return fmt.Errorf("failed to create session for non-interactive mode: %w", err)
	}

	if autoCompactTokens > 0 {
		app.AgentCoordinator.SetAutoCompactTokens(sess.ID, autoCompactTokens)
	}

	if continueSessionID != "" || useLast {
		slog.Info("Continuing session for non-interactive run", "session_id", sess.ID)
	} else {
		slog.Info("Created session for non-interactive run", "session_id", sess.ID)
	}

	// Automatically approve all permission requests for this non-interactive
	// session.
	app.Permissions.AutoApproveSession(sess.ID)

	type response struct {
		result *fantasy.AgentResult
		err    error
	}
	done := make(chan response, 1)

	go func(ctx context.Context, sessionID, prompt string) {
		result, err := app.AgentCoordinator.Run(ctx, sess.ID, prompt)
		if err != nil {
			done <- response{
				err: fmt.Errorf("failed to start agent processing stream: %w", err),
			}
			return
		}
		done <- response{
			result: result,
		}
	}(ctx, sess.ID, prompt)

	messageEvents := app.Messages.Subscribe(ctx)
	messageReadBytes := make(map[string]int)
	var printed bool

	defer func() {
		if progress && stderrTTY {
			_, _ = fmt.Fprintf(os.Stderr, ansi.ResetProgressBar)
		}

		// Always print a newline at the end. If output is a TTY this will
		// prevent the prompt from overwriting the last line of output.
		_, _ = fmt.Fprintln(output)
	}()

	for {
		if progress && stderrTTY {
			// HACK: Reinitialize the terminal progress bar on every iteration
			// so it doesn't get hidden by the terminal due to inactivity.
			_, _ = fmt.Fprintf(os.Stderr, ansi.SetIndeterminateProgressBar)
		}

		select {
		case result := <-done:
			stopSpinner()
			if result.err != nil {
				if errors.Is(result.err, context.Canceled) || errors.Is(result.err, agent.ErrRequestCancelled) {
					slog.Debug("Non-interactive: agent processing cancelled", "session_id", sess.ID)
					return nil
				}
				return fmt.Errorf("agent processing failed: %w", result.err)
			}
			return nil

		case event := <-messageEvents:
			msg := event.Payload
			if msg.SessionID == sess.ID && msg.Role == message.Assistant && len(msg.Parts) > 0 {
				stopSpinner()

				content := msg.Content().String()
				readBytes := messageReadBytes[msg.ID]

				if len(content) < readBytes {
					slog.Error("Non-interactive: message content is shorter than read bytes", "message_length", len(content), "read_bytes", readBytes)
					return fmt.Errorf("message content is shorter than read bytes: %d < %d", len(content), readBytes)
				}

				part := content[readBytes:]
				// Trim leading whitespace. Sometimes the LLM includes leading
				// formatting and intentation, which we don't want here.
				if readBytes == 0 {
					part = strings.TrimLeft(part, " \t")
				}
				// Ignore initial whitespace-only messages.
				if printed || strings.TrimSpace(part) != "" {
					printed = true
					fmt.Fprint(output, part)
				}
				messageReadBytes[msg.ID] = len(content)
			}

		case <-ctx.Done():
			stopSpinner()
			return ctx.Err()
		}
	}
}

func (app *App) UpdateAgentModel(ctx context.Context) error {
	if app.AgentCoordinator == nil {
		return fmt.Errorf("agent configuration is missing")
	}
	return app.AgentCoordinator.UpdateModels(ctx)
}

// overrideModelsForNonInteractive parses the model strings and temporarily
// overrides the model configurations, then rebuilds the agent.
// Format: "model-name" (searches all providers) or "provider/model-name".
// Model matching is case-insensitive.
// If largeModel is provided but smallModel is not, the small model defaults to
// the provider's default small model.
func (app *App) overrideModelsForNonInteractive(ctx context.Context, largeModel, smallModel string) error {
	providers := app.config.Config().Providers.Copy()

	largeMatches, smallMatches, err := findModels(providers, largeModel, smallModel)
	if err != nil {
		return err
	}

	var largeProviderID string

	// Override large model.
	if largeModel != "" {
		found, err := validateMatches(largeMatches, largeModel, "large")
		if err != nil {
			return err
		}
		largeProviderID = found.provider
		slog.Info("Overriding large model for non-interactive run", "provider", found.provider, "model", found.modelID)
		app.config.Config().Models[config.SelectedModelTypeLarge] = config.SelectedModel{
			Provider: found.provider,
			Model:    found.modelID,
		}
	}

	// Override small model.
	switch {
	case smallModel != "":
		found, err := validateMatches(smallMatches, smallModel, "small")
		if err != nil {
			return err
		}
		slog.Info("Overriding small model for non-interactive run", "provider", found.provider, "model", found.modelID)
		app.config.Config().Models[config.SelectedModelTypeSmall] = config.SelectedModel{
			Provider: found.provider,
			Model:    found.modelID,
		}

	case largeModel != "":
		// No small model specified, but large model was - use provider's default.
		smallCfg := app.GetDefaultSmallModel(largeProviderID)
		app.config.Config().Models[config.SelectedModelTypeSmall] = smallCfg
	}

	return app.AgentCoordinator.UpdateModels(ctx)
}

// GetDefaultSmallModel returns the default small model for the given
// provider. Falls back to the large model if no default is found.
func (app *App) GetDefaultSmallModel(providerID string) config.SelectedModel {
	cfg := app.config.Config()
	largeModelCfg := cfg.Models[config.SelectedModelTypeLarge]

	// Find the provider in the known providers list to get its default small model.
	knownProviders, _ := config.Providers(cfg)
	var knownProvider *catwalk.Provider
	for _, p := range knownProviders {
		if string(p.ID) == providerID {
			knownProvider = &p
			break
		}
	}

	// For unknown/local providers, use the large model as small.
	if knownProvider == nil {
		slog.Warn("Using large model as small model for unknown provider", "provider", providerID, "model", largeModelCfg.Model)
		return largeModelCfg
	}

	defaultSmallModelID := knownProvider.DefaultSmallModelID
	model := cfg.GetModel(providerID, defaultSmallModelID)
	if model == nil {
		slog.Warn("Default small model not found, using large model", "provider", providerID, "model", largeModelCfg.Model)
		return largeModelCfg
	}

	slog.Info("Using provider default small model", "provider", providerID, "model", defaultSmallModelID)
	return config.SelectedModel{
		Provider:        providerID,
		Model:           defaultSmallModelID,
		MaxTokens:       model.DefaultMaxTokens,
		ReasoningEffort: model.DefaultReasoningEffort,
	}
}

func (app *App) setupEvents() {
	ctx, cancel := context.WithCancel(app.globalCtx)
	app.eventsCtx = ctx
	setupSubscriber(ctx, app.serviceEventsWG, "sessions", app.Sessions.Subscribe, app.events)
	setupSubscriber(ctx, app.serviceEventsWG, "messages", app.Messages.Subscribe, app.events)
	setupSubscriber(ctx, app.serviceEventsWG, "permissions", app.Permissions.Subscribe, app.events)
	setupSubscriber(ctx, app.serviceEventsWG, "permissions-notifications", app.Permissions.SubscribeNotifications, app.events)
	setupSubscriber(ctx, app.serviceEventsWG, "history", app.History.Subscribe, app.events)
	setupSubscriber(ctx, app.serviceEventsWG, "agent-notifications", app.agentNotifications.Subscribe, app.events)
	setupSubscriber(ctx, app.serviceEventsWG, "mcp", mcp.SubscribeEvents, app.events)
	setupSubscriber(ctx, app.serviceEventsWG, "lsp", SubscribeLSPEvents, app.events)
	setupSubscriber(ctx, app.serviceEventsWG, "skills", skills.SubscribeEvents, app.events)
	cleanupFunc := func(context.Context) error {
		cancel()
		app.serviceEventsWG.Wait()
		app.events.Shutdown()
		return nil
	}
	app.cleanupFuncs = append(app.cleanupFuncs, cleanupFunc)
}

func setupSubscriber[T any](
	ctx context.Context,
	wg *sync.WaitGroup,
	name string,
	subscriber func(context.Context) <-chan pubsub.Event[T],
	broker *pubsub.Broker[tea.Msg],
) {
	wg.Go(func() {
		subCh := subscriber(ctx)
		for {
			select {
			case event, ok := <-subCh:
				if !ok {
					slog.Debug("Subscription channel closed", "name", name)
					return
				}
				broker.Publish(pubsub.UpdatedEvent, tea.Msg(event))
			case <-ctx.Done():
				slog.Debug("Subscription cancelled", "name", name)
				return
			}
		}
	})
}

func (app *App) InitCoderAgent(ctx context.Context) error {
	coderAgentCfg := app.config.Config().Agents[config.AgentCoder]
	if coderAgentCfg.ID == "" {
		return fmt.Errorf("coder agent configuration is missing")
	}
	var err error
	app.AgentCoordinator, err = agent.NewCoordinator(
		ctx,
		app.config,
		app.Sessions,
		app.Messages,
		app.Permissions,
		app.History,
		app.FileTracker,
		app.LSPManager,
		app.agentNotifications,
	)
	if err != nil {
		slog.Error("Failed to create coder agent", "err", err)
		return err
	}
	return nil
}

// Subscribe sends events to the TUI as tea.Msgs.
func (app *App) Subscribe(program *tea.Program) {
	defer log.RecoverPanic("app.Subscribe", func() {
		slog.Info("TUI subscription panic: attempting graceful shutdown")
		program.Quit()
	})

	app.tuiWG.Add(1)
	tuiCtx, tuiCancel := context.WithCancel(app.globalCtx)
	app.cleanupFuncs = append(app.cleanupFuncs, func(context.Context) error {
		slog.Debug("Cancelling TUI message handler")
		tuiCancel()
		app.tuiWG.Wait()
		return nil
	})
	defer app.tuiWG.Done()

	app.tuiProgram = program

	// Start Telegram→TUI forwarding if a bot is already running.
	app.telegramMu.Lock()
	sess := app.telegramBot
	app.telegramMu.Unlock()
	if sess != nil {
		go app.forwardTelegramToTUI(sess.ctx, sess)
	}

	events := app.events.Subscribe(tuiCtx)

	for {
		select {
		case <-tuiCtx.Done():
			slog.Debug("TUI message handler shutting down")
			return
		case ev, ok := <-events:
			if !ok {
				slog.Debug("TUI message channel closed")
				return
			}
			program.Send(ev.Payload)
		}
	}
}

// forwardTelegramToTUI forwards incoming Telegram messages and callback
// queries for the bot's current session to the TUI program.
func (app *App) forwardTelegramToTUI(ctx context.Context, sess *telegramSession) {
	for {
		select {
		case <-ctx.Done():
			return
		case msg, ok := <-sess.bot.Incoming():
			if !ok {
				return
			}
			if app.tuiProgram == nil {
				continue
			}
			app.tuiProgram.Send(telegram.IncomingMessage{SessionID: sess.target(), Text: msg})
		case cb, ok := <-sess.bot.Callbacks():
			if !ok {
				return
			}
			if app.tuiProgram == nil {
				continue
			}
			app.tuiProgram.Send(cb)
		}
	}
}

// Shutdown performs a graceful shutdown of the application.
func (app *App) Shutdown() {
	start := time.Now()
	defer func() { slog.Debug("Shutdown took " + time.Since(start).String()) }()

	// First, cancel all agents and wait for them to finish. This must complete
	// before closing the DB so agents can finish writing their state.
	if app.AgentCoordinator != nil {
		app.AgentCoordinator.CancelAll()
	}

	// Shared shutdown context for all timeout-bounded cleanup.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Drain any debounced message updates before the DB-close cleanup
	// runs in the parallel block below. message.Service buffers
	// streaming deltas (see internal/message/message.go) and we must
	// land them while the connection is still open.
	if app.Messages != nil {
		if err := app.Messages.FlushAll(shutdownCtx); err != nil {
			slog.Error("Failed to flush pending message updates on shutdown", "error", err)
		}
	}

	// Stop the Telegram mirror bot and flush anything still buffered.
	app.telegramMu.Lock()
	tgSess := app.telegramBot
	app.telegramBot = nil
	app.telegramMu.Unlock()
	if tgSess != nil {
		tgSess.cancel()
		tgSess.bot.Shutdown(2 * time.Second)
	}

	app.StopWebServer()

	// Now run remaining cleanup tasks in parallel.
	var wg sync.WaitGroup

	// Send exit event
	wg.Go(func() {
		event.AppExited()
	})

	// Kill all background shells.
	wg.Go(func() {
		shell.GetBackgroundShellManager().KillAll(shutdownCtx)
	})

	// Shutdown all LSP clients.
	wg.Go(func() {
		app.LSPManager.KillAll(shutdownCtx)
	})

	// Call all cleanup functions.
	for _, cleanup := range app.cleanupFuncs {
		if cleanup != nil {
			wg.Go(func() {
				if err := cleanup(shutdownCtx); err != nil {
					slog.Error("Failed to cleanup app properly on shutdown", "error", err)
				}
			})
		}
	}
	wg.Wait()
}

// checkForUpdates checks for available updates.
func (app *App) checkForUpdates(ctx context.Context) {
	checkCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	info, err := update.Check(checkCtx, version.Version, update.Default)
	if err != nil || !info.Available() {
		return
	}
	app.events.Publish(pubsub.UpdatedEvent, UpdateAvailableMsg{
		CurrentVersion: info.Current,
		LatestVersion:  info.Latest,
		IsDevelopment:  info.IsDevelopment(),
	})
}
