package web

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/abbayosua/skynet/internal/message"
	"github.com/abbayosua/skynet/internal/permission"
	"github.com/abbayosua/skynet/internal/pubsub"
	"github.com/abbayosua/skynet/internal/scheduler"
	"github.com/abbayosua/skynet/internal/session"
	"github.com/stretchr/testify/require"
)

type fakeBackend struct {
	events        chan any
	session       session.Session
	sessions      []session.Session
	messages      []message.Message
	runCh         chan string
	cancelCh      chan string
	selectCh      chan string
	grantCh       chan permission.PermissionRequest
	persistCh     chan permission.PermissionRequest
	denyCh        chan permission.PermissionRequest
	ready         bool
	busy          bool
	contextWindow int64
	autoMu        sync.Mutex
	autonomous    bool
	routines      []scheduler.Routine
	routineState  map[string]scheduler.RoutineState
}

func newFakeBackend() *fakeBackend {
	return &fakeBackend{
		events:        make(chan any, 16),
		runCh:         make(chan string, 4),
		cancelCh:      make(chan string, 4),
		selectCh:      make(chan string, 4),
		grantCh:       make(chan permission.PermissionRequest, 4),
		persistCh:     make(chan permission.PermissionRequest, 4),
		denyCh:        make(chan permission.PermissionRequest, 4),
		ready:         true,
		contextWindow: 200_000,
		session: session.Session{
			ID:    "session-1",
			Title: "Test Session",
		},
		sessions: []session.Session{
			{ID: "session-1", Title: "Test Session"},
		},
	}
}

func (f *fakeBackend) Events(context.Context) <-chan any { return f.events }

func (f *fakeBackend) GetSession(_ context.Context, sessionID string) (session.Session, error) {
	if f.session.ID == sessionID {
		return f.session, nil
	}
	for _, sess := range f.sessions {
		if sess.ID == sessionID {
			return sess, nil
		}
	}
	return session.Session{}, errors.New("not found")
}

func (f *fakeBackend) ListSessions(context.Context) ([]session.Session, error) {
	return f.sessions, nil
}

func (f *fakeBackend) CreateSession(_ context.Context, title string) (session.Session, error) {
	sess := session.Session{ID: "session-new", Title: title}
	f.sessions = append(f.sessions, sess)
	return sess, nil
}

func (f *fakeBackend) SelectSession(sessionID string) { f.selectCh <- sessionID }

func (f *fakeBackend) ListMessages(context.Context, string) ([]message.Message, error) {
	return f.messages, nil
}

func (f *fakeBackend) Run(_ context.Context, _ string, prompt string) error {
	f.runCh <- prompt
	return nil
}

func (f *fakeBackend) Cancel(sessionID string) { f.cancelCh <- sessionID }

func (f *fakeBackend) IsSessionBusy(string) bool { return f.busy }

func (f *fakeBackend) AgentReady() bool { return f.ready }

func (f *fakeBackend) AgentModel() (string, string) { return "test-provider", "test-model" }

func (f *fakeBackend) ContextWindow() int64 { return f.contextWindow }

func (f *fakeBackend) WorkingDir() string { return "/tmp/project" }

func (f *fakeBackend) SetAutonomous(sessionID string, enabled bool) error {
	f.autoMu.Lock()
	f.autonomous = enabled
	f.autoMu.Unlock()
	return nil
}

func (f *fakeBackend) AutonomousMode() bool {
	f.autoMu.Lock()
	defer f.autoMu.Unlock()
	return f.autonomous
}

func (f *fakeBackend) Routines() ([]scheduler.Routine, map[string]scheduler.RoutineState, error) {
	return f.routines, f.routineState, nil
}

func (f *fakeBackend) PermissionGrant(p permission.PermissionRequest) { f.grantCh <- p }

func (f *fakeBackend) PermissionGrantPersistent(p permission.PermissionRequest) {
	f.persistCh <- p
}

func (f *fakeBackend) PermissionDeny(p permission.PermissionRequest) { f.denyCh <- p }

func startTestServer(t *testing.T) (*Server, *fakeBackend, string, *http.Cookie) {
	t.Helper()
	backend := newFakeBackend()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	srv, err := Start(ctx, backend, 0, false)
	require.NoError(t, err)
	srv.SetTarget("session-1")
	t.Cleanup(func() {
		require.NoError(t, srv.Close())
	})

	u, err := url.Parse(srv.URL())
	require.NoError(t, err)
	base := u.Scheme + "://" + u.Host
	cookie := &http.Cookie{Name: srv.cookieName, Value: u.Query().Get("token")}
	return srv, backend, base, cookie
}

func TestStartUsesNextPortWhenRequestedPortIsBusy(t *testing.T) {
	t.Parallel()

	blocker, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = blocker.Close() })

	blockedPort := blocker.Addr().(*net.TCPAddr).Port
	if blockedPort >= 65535 {
		t.Skip("ephemeral listener picked the last port")
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	srv, err := Start(ctx, newFakeBackend(), blockedPort, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, srv.Close()) })

	actualPort := srv.listener.Addr().(*net.TCPAddr).Port
	require.NotEqual(t, blockedPort, actualPort)
	require.Greater(t, actualPort, blockedPort)
}

func TestTokenCookiesAreScopedPerPort(t *testing.T) {
	t.Parallel()

	_, _, base1, cookie1 := startTestServer(t)
	_, _, base2, cookie2 := startTestServer(t)
	require.NotEqual(t, cookie1.Name, cookie2.Name)

	client := &http.Client{}
	stateStatus := func(base string, cookie *http.Cookie) int {
		req, err := http.NewRequest(http.MethodGet, base+"/api/state", nil)
		require.NoError(t, err)
		req.AddCookie(cookie)
		resp, err := client.Do(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	require.Equal(t, http.StatusOK, stateStatus(base1, cookie1))
	require.Equal(t, http.StatusUnauthorized, stateStatus(base1, cookie2))
	require.Equal(t, http.StatusOK, stateStatus(base2, cookie2))
	require.Equal(t, http.StatusUnauthorized, stateStatus(base2, cookie1))
}

func TestNoTokenAllowsDirectBrowserAccess(t *testing.T) {
	t.Parallel()

	backend := newFakeBackend()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	srv, err := Start(ctx, backend, 0, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, srv.Close()) })
	srv.SetTarget("session-1")

	require.NotContains(t, srv.URL(), "token=")
	u, err := url.Parse(srv.URL())
	require.NoError(t, err)

	base := u.Scheme + "://" + u.Host
	resp, err := http.Get(base + "/api/state")
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Contains(t, resp.Header.Get("Content-Security-Policy"), "frame-ancestors *")
	require.Empty(t, resp.Header.Get("X-Frame-Options"))

	publicHost := "test.trycloudflare.com"
	req, err := http.NewRequest(http.MethodGet, base+"/api/state", nil)
	require.NoError(t, err)
	req.Host = publicHost
	resp, err = http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	req, err = http.NewRequest(http.MethodPost, base+"/api/prompt", strings.NewReader(`{"text":"via tunnel"}`))
	require.NoError(t, err)
	req.Host = publicHost
	req.Header.Set("Origin", "https://"+publicHost)
	req.Header.Set("Content-Type", "application/json")
	resp, err = http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusAccepted, resp.StatusCode)
	require.Equal(t, "via tunnel", <-backend.runCh)

	req, err = http.NewRequest(http.MethodPost, base+"/api/prompt", strings.NewReader(`{"text":"cross site"}`))
	require.NoError(t, err)
	req.Host = publicHost
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("Content-Type", "application/json")
	resp, err = http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
}

func TestAuthAndState(t *testing.T) {
	t.Parallel()

	srv, backend, base, cookie := startTestServer(t)
	backend.messages = []message.Message{{
		ID:        "msg-1",
		SessionID: "session-1",
		Role:      message.User,
		Parts:     []message.ContentPart{message.TextContent{Text: "hello"}},
	}}

	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}

	resp, err := client.Get(base + "/api/state")
	require.NoError(t, err)
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	_ = resp.Body.Close()

	req, err := http.NewRequest(http.MethodGet, base+"/api/state", nil)
	require.NoError(t, err)
	req.Host = "evil.example"
	req.AddCookie(cookie)
	resp, err = client.Do(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
	_ = resp.Body.Close()

	resp, err = client.Get(srv.URL())
	require.NoError(t, err)
	require.Equal(t, http.StatusFound, resp.StatusCode)
	require.Equal(t, "/", resp.Header.Get("Location"))
	_ = resp.Body.Close()

	req, err = http.NewRequest(http.MethodGet, base+"/api/state", nil)
	require.NoError(t, err)
	req.AddCookie(cookie)
	resp, err = client.Do(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	var state State
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&state))
	_ = resp.Body.Close()
	require.Equal(t, "session-1", state.Session.ID)
	require.Equal(t, "test-provider", state.Provider)
	require.Equal(t, "test-model", state.Model)
	require.Equal(t, int64(200_000), state.ContextWindow)
	require.Len(t, state.Messages, 1)
	require.Equal(t, "hello", state.Messages[0].Parts[0].Text)
}

func TestSessionListCreateAndSelect(t *testing.T) {
	t.Parallel()

	_, backend, base, cookie := startTestServer(t)
	backend.sessions = append(backend.sessions, session.Session{ID: "session-2", Title: "Second"})
	client := &http.Client{}

	get := func(path string) *http.Response {
		req, err := http.NewRequest(http.MethodGet, base+path, nil)
		require.NoError(t, err)
		req.AddCookie(cookie)
		resp, err := client.Do(req)
		require.NoError(t, err)
		return resp
	}
	post := func(path string) *http.Response {
		req, err := http.NewRequest(http.MethodPost, base+path, nil)
		require.NoError(t, err)
		req.AddCookie(cookie)
		resp, err := client.Do(req)
		require.NoError(t, err)
		return resp
	}

	resp := get("/api/sessions")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var list struct {
		Sessions         []SessionInfo `json:"sessions"`
		CurrentSessionID string        `json:"current_session_id"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&list))
	_ = resp.Body.Close()
	require.Len(t, list.Sessions, 2)
	require.Equal(t, "session-1", list.CurrentSessionID)

	resp = post("/api/sessions/session-2/select")
	require.Equal(t, http.StatusAccepted, resp.StatusCode)
	_ = resp.Body.Close()
	require.Equal(t, "session-2", <-backend.selectCh)

	resp = post("/api/sessions")
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	_ = resp.Body.Close()
	require.Equal(t, "session-new", <-backend.selectCh)
}

func TestPromptCancelAndPermission(t *testing.T) {
	t.Parallel()

	_, backend, base, cookie := startTestServer(t)
	client := &http.Client{}

	post := func(path, body string) *http.Response {
		req, err := http.NewRequest(http.MethodPost, base+path, strings.NewReader(body))
		require.NoError(t, err)
		req.AddCookie(cookie)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		require.NoError(t, err)
		return resp
	}

	resp := post("/api/prompt", `{"text":"do it"}`)
	require.Equal(t, http.StatusAccepted, resp.StatusCode)
	_ = resp.Body.Close()
	require.Equal(t, "do it", <-backend.runCh)

	resp = post("/api/cancel", `{}`)
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
	_ = resp.Body.Close()
	require.Equal(t, "session-1", <-backend.cancelCh)

	perm := permission.PermissionRequest{
		ID:         "perm-1",
		SessionID:  "session-1",
		ToolCallID: "tool-1",
		ToolName:   "bash",
		Action:     "run",
		Path:       "/tmp/project",
	}
	backend.events <- pubsub.Event[permission.PermissionRequest]{
		Type:    pubsub.CreatedEvent,
		Payload: perm,
	}

	require.Eventually(t, func() bool {
		req, err := http.NewRequest(http.MethodGet, base+"/api/state", nil)
		require.NoError(t, err)
		req.AddCookie(cookie)
		resp, err := client.Do(req)
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		var state State
		if err := json.NewDecoder(resp.Body).Decode(&state); err != nil {
			return false
		}
		return len(state.Permissions) == 1
	}, 2*time.Second, 20*time.Millisecond)

	resp = post("/api/permissions/perm-1", `{"action":"allow"}`)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()
	require.Equal(t, perm, <-backend.grantCh)

	resp = post("/api/permissions/perm-1", `{"action":"allow"}`)
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	_ = resp.Body.Close()
}

func TestSSEStreamsMessages(t *testing.T) {
	t.Parallel()

	_, backend, base, cookie := startTestServer(t)
	client := &http.Client{}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/events", nil)
	require.NoError(t, err)
	req.AddCookie(cookie)
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	backend.session = session.Session{ID: "session-1", Title: "Test Session"}
	backend.events <- pubsub.Event[message.Message]{
		Type: pubsub.CreatedEvent,
		Payload: message.Message{
			ID:        "msg-1",
			SessionID: "session-1",
			Role:      message.Assistant,
			Parts:     []message.ContentPart{message.TextContent{Text: "streamed"}},
		},
	}

	reader := bufio.NewReader(resp.Body)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		line, err := reader.ReadString('\n')
		require.NoError(t, err)
		if strings.TrimSpace(line) != "event: message" {
			continue
		}
		dataLine, err := reader.ReadString('\n')
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(dataLine, "data: "))
		require.Contains(t, dataLine, "streamed")
		return
	}
	t.Fatal("did not receive message SSE event")
}

func TestIndexAndAssets(t *testing.T) {
	t.Parallel()

	_, _, base, cookie := startTestServer(t)
	client := &http.Client{}

	req, err := http.NewRequest(http.MethodGet, base+"/", nil)
	require.NoError(t, err)
	req.AddCookie(cookie)
	resp, err := client.Do(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Contains(t, string(body), "SKYNET")
	_ = resp.Body.Close()

	req, err = http.NewRequest(http.MethodGet, base+"/assets/app.js", nil)
	require.NoError(t, err)
	req.AddCookie(cookie)
	resp, err = client.Do(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Contains(t, resp.Header.Get("Content-Type"), "javascript")
	_ = resp.Body.Close()
}

func TestAutonomousAndRoutinesEndpoints(t *testing.T) {
	t.Parallel()

	_, backend, base, cookie := startTestServer(t)
	backend.routines = []scheduler.Routine{{
		Name:     "morning",
		Schedule: "0 9 * * *",
		Prompt:   "do it",
	}}
	backend.routineState = map[string]scheduler.RoutineState{
		"morning": {RunCount: 2, LastResult: "ok"},
	}

	client := &http.Client{}
	post := func(path, body string) *http.Response {
		req, err := http.NewRequest(http.MethodPost, base+path, strings.NewReader(body))
		require.NoError(t, err)
		req.AddCookie(cookie)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		require.NoError(t, err)
		return resp
	}
	get := func(path string) *http.Response {
		req, err := http.NewRequest(http.MethodGet, base+path, nil)
		require.NoError(t, err)
		req.AddCookie(cookie)
		resp, err := client.Do(req)
		require.NoError(t, err)
		return resp
	}

	resp := post("/api/autonomous", `{"enabled":true}`)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()
	require.True(t, backend.AutonomousMode())

	resp = post("/api/autonomous", `{"enabled":false}`)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()
	require.False(t, backend.AutonomousMode())

	resp = post("/api/autonomous", `not-json`)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	_ = resp.Body.Close()

	resp = post("/api/autonomous", `{"enabled":true}`)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()

	resp = get("/api/state")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var state State
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&state))
	_ = resp.Body.Close()
	require.True(t, state.Autonomous)

	resp = get("/api/routines")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var routinesResp struct {
		Path       string                            `json:"path"`
		Routines   []scheduler.Routine               `json:"routines"`
		State      map[string]scheduler.RoutineState `json:"state"`
		Autonomous bool                              `json:"autonomous"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&routinesResp))
	_ = resp.Body.Close()
	require.True(t, routinesResp.Autonomous)
	require.Len(t, routinesResp.Routines, 1)
	require.Equal(t, "morning", routinesResp.Routines[0].Name)
	require.Equal(t, "0 9 * * *", routinesResp.Routines[0].Schedule)
	require.Equal(t, 2, routinesResp.State["morning"].RunCount)
	require.Equal(t, "ok", routinesResp.State["morning"].LastResult)
	require.Contains(t, routinesResp.Path, ".agents")
}
