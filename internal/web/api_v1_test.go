package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/abbayosua/skynet/internal/message"
	"github.com/abbayosua/skynet/internal/permission"
	"github.com/abbayosua/skynet/internal/pubsub"
	"github.com/stretchr/testify/require"
)

type v1FakeBackend struct {
	*fakeBackend
	mu       sync.Mutex
	release  chan struct{}
	released bool
}

func newV1FakeBackend() *v1FakeBackend {
	return &v1FakeBackend{fakeBackend: newFakeBackend()}
}

func (v *v1FakeBackend) ListMessages(ctx context.Context, sessionID string) ([]message.Message, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	out := make([]message.Message, len(v.messages))
	copy(out, v.messages)
	return out, nil
}

func (v *v1FakeBackend) appendMsg(m message.Message) {
	v.mu.Lock()
	v.messages = append(v.messages, m)
	v.mu.Unlock()
}

func (v *v1FakeBackend) Run(_ context.Context, sessionID, prompt string) error {
	v.appendMsg(message.Message{
		ID:        "user-" + prompt,
		SessionID: sessionID,
		Role:      message.User,
		Parts:     []message.ContentPart{message.TextContent{Text: prompt}},
	})
	if v.release != nil {
		<-v.release
	}
	v.appendMsg(message.Message{
		ID:        "assistant-" + prompt,
		SessionID: sessionID,
		Role:      message.Assistant,
		Parts: []message.ContentPart{
			message.ToolCall{ID: "tc-1", Name: "grep", Finished: true},
			message.TextContent{Text: "v1 answer"},
			message.Finish{Reason: message.FinishReasonEndTurn},
		},
	})
	return nil
}

func startV1TestServer(t *testing.T, backend *v1FakeBackend) string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	srv, err := Start(ctx, backend, 0, true)
	require.NoError(t, err)
	srv.SetTarget("session-1")
	t.Cleanup(func() { require.NoError(t, srv.Close()) })

	u, err := url.Parse(srv.URL())
	require.NoError(t, err)
	return u.Scheme + "://" + u.Host
}

func v1Do(t *testing.T, method, url, body string) (int, map[string]any) {
	t.Helper()
	client := &http.Client{Timeout: 10 * time.Second}
	var reader *strings.Reader
	if body != "" {
		reader = strings.NewReader(body)
	} else {
		reader = strings.NewReader("")
	}
	req, err := http.NewRequest(method, url, reader)
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	var out map[string]any
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
	return resp.StatusCode, out
}

func TestV1PromptWaitAndIdempotency(t *testing.T) {
	t.Parallel()
	backend := newV1FakeBackend()
	base := startV1TestServer(t, backend)

	status, out := v1Do(t, http.MethodGet, base+"/api/v1/sessions", "")
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "session-1", out["current_session_id"])

	status, out = v1Do(t, http.MethodPost, base+"/api/v1/sessions",
		`{"title":"Agent session"}`)
	require.Equal(t, http.StatusCreated, status)
	require.Equal(t, "session-new", out["id"])
	select {
	case selected := <-backend.selectCh:
		t.Fatalf("v1 create must not select session in TUI, got %q", selected)
	default:
	}

	status, out = v1Do(t, http.MethodPost,
		base+"/api/v1/sessions/session-1/prompt",
		`{"text":"hello","wait_s":10,"idempotency_key":"k1"}`)
	require.Equal(t, http.StatusOK, status, fmt.Sprint(out))
	require.Equal(t, v1RunStatusDone, out["status"])
	require.Equal(t, "v1 answer", out["text"])
	require.Equal(t, "end_turn", out["finish_reason"])
	runID, _ := out["run_id"].(string)
	require.NotEmpty(t, runID)
	tools, _ := out["tools"].([]any)
	require.Len(t, tools, 1)

	status, again := v1Do(t, http.MethodPost,
		base+"/api/v1/sessions/session-1/prompt",
		`{"text":"hello","wait_s":10,"idempotency_key":"k1"}`)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, runID, again["run_id"])

	status, out = v1Do(t, http.MethodGet,
		base+"/api/v1/sessions/session-1/messages?after=0&limit=50", "")
	require.Equal(t, http.StatusOK, status)
	require.EqualValues(t, 2, out["total"])
	msgs, _ := out["messages"].([]any)
	require.Len(t, msgs, 2)
	first, _ := msgs[0].(map[string]any)
	require.EqualValues(t, 1, first["seq"])
	require.Equal(t, "hello", first["text"])
}

func TestV1BusyConflict(t *testing.T) {
	t.Parallel()
	backend := newV1FakeBackend()
	backend.busy = true
	base := startV1TestServer(t, backend)

	status, out := v1Do(t, http.MethodPost,
		base+"/api/v1/sessions/session-1/prompt", `{"text":"x"}`)
	require.Equal(t, http.StatusConflict, status)
	errBody, _ := out["error"].(map[string]any)
	require.Equal(t, "session_busy", errBody["code"])
	require.Equal(t, true, errBody["retryable"])
}

func TestV1PermissionFlow(t *testing.T) {
	t.Parallel()
	backend := newV1FakeBackend()
	backend.release = make(chan struct{})
	base := startV1TestServer(t, backend)

	status, out := v1Do(t, http.MethodPost,
		base+"/api/v1/sessions/session-1/prompt", `{"text":"do it"}`)
	require.Equal(t, http.StatusAccepted, status, fmt.Sprint(out))
	runID, _ := out["run_id"].(string)
	require.NotEmpty(t, runID)

	backend.events <- pubsub.Event[permission.PermissionRequest]{
		Payload: permission.PermissionRequest{
			ID: "perm-1", SessionID: "session-1", ToolCallID: "tc-1",
			ToolName: "bash", Description: "run ls",
		},
	}

	require.Eventually(t, func() bool {
		_, view := v1Do(t, http.MethodGet, base+"/api/v1/runs/"+runID, "")
		return view["status"] == v1RunStatusWaiting
	}, 3*time.Second, 50*time.Millisecond)

	status, out = v1Do(t, http.MethodPost,
		base+"/api/v1/runs/"+runID+"/permissions/perm-1", `{"action":"allow"}`)
	require.Equal(t, http.StatusOK, status, fmt.Sprint(out))
	perm := <-backend.grantCh
	require.Equal(t, "perm-1", perm.ID)

	close(backend.release)

	require.Eventually(t, func() bool {
		_, view := v1Do(t, http.MethodGet, base+"/api/v1/runs/"+runID, "")
		return view["status"] == v1RunStatusDone && view["text"] == "v1 answer"
	}, 3*time.Second, 50*time.Millisecond)
}

func TestV1HostAndNoTokenViaTunnelShape(t *testing.T) {
	t.Parallel()
	backend := newV1FakeBackend()
	base := startV1TestServer(t, backend)

	req, err := http.NewRequest(http.MethodPost,
		base+"/api/v1/sessions/session-1/prompt",
		strings.NewReader(`{"text":"via public host","wait_s":10}`))
	require.NoError(t, err)
	req.Host = "example.trycloudflare.com"
	req.Header.Set("Origin", "https://example.trycloudflare.com")
	req.Header.Set("Content-Type", "application/json")

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var out map[string]any
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
	require.Equal(t, v1RunStatusDone, out["status"])
	require.Equal(t, "v1 answer", out["text"])
}
