package web

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/abbayosua/skynet/internal/message"
	"github.com/abbayosua/skynet/internal/permission"
	"github.com/abbayosua/skynet/internal/pubsub"
	"github.com/abbayosua/skynet/internal/session"
	"github.com/stretchr/testify/require"
)

type fakeBackend struct {
	events    chan any
	session   session.Session
	messages  []message.Message
	runCh     chan string
	cancelCh  chan string
	grantCh   chan permission.PermissionRequest
	persistCh chan permission.PermissionRequest
	denyCh    chan permission.PermissionRequest
	ready     bool
	busy      bool
}

func newFakeBackend() *fakeBackend {
	return &fakeBackend{
		events:    make(chan any, 16),
		runCh:     make(chan string, 4),
		cancelCh:  make(chan string, 4),
		grantCh:   make(chan permission.PermissionRequest, 4),
		persistCh: make(chan permission.PermissionRequest, 4),
		denyCh:    make(chan permission.PermissionRequest, 4),
		ready:     true,
		session: session.Session{
			ID:    "session-1",
			Title: "Test Session",
		},
	}
}

func (f *fakeBackend) Events(context.Context) <-chan any { return f.events }

func (f *fakeBackend) GetSession(context.Context, string) (session.Session, error) {
	if f.session.ID == "" {
		return session.Session{}, errors.New("not found")
	}
	return f.session, nil
}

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

func (f *fakeBackend) WorkingDir() string { return "/tmp/project" }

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

	srv, err := Start(ctx, backend, 0)
	require.NoError(t, err)
	srv.SetTarget("session-1")
	t.Cleanup(func() {
		require.NoError(t, srv.Close())
	})

	u, err := url.Parse(srv.URL())
	require.NoError(t, err)
	base := u.Scheme + "://" + u.Host
	cookie := &http.Cookie{Name: webCookieName, Value: u.Query().Get("token")}
	return srv, backend, base, cookie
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
	require.Len(t, state.Messages, 1)
	require.Equal(t, "hello", state.Messages[0].Parts[0].Text)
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
