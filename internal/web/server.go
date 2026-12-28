package web

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/abbayosua/skynet/internal/agent/notify"
	"github.com/abbayosua/skynet/internal/message"
	"github.com/abbayosua/skynet/internal/permission"
	"github.com/abbayosua/skynet/internal/pubsub"
	"github.com/abbayosua/skynet/internal/scheduler"
	"github.com/abbayosua/skynet/internal/session"
)

const (
	webCookieName     = "skynet_web_token"
	maxRequestBody    = 1 << 20
	eventBufferSize   = 256
	heartbeatInterval = 5 * time.Second
	shutdownTimeout   = 2 * time.Second
)

//go:embed assets/*
var assetsFS embed.FS

type Server struct {
	backend    Backend
	listener   net.Listener
	httpServer *http.Server
	mux        *http.ServeMux
	noToken    bool
	token      string
	cookieName string
	hub        *eventHub

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	targetMu sync.RWMutex
	target   string

	pendingMu sync.Mutex
	pending   map[string]permission.PermissionRequest

	runsMu      sync.Mutex
	runs        map[string]*v1Run
	idempotency map[string]v1IdempotencyRecord
}

func Start(ctx context.Context, backend Backend, port int, noToken bool) (*Server, error) {
	if backend == nil {
		return nil, errors.New("web: backend is nil")
	}
	if port < 0 || port > 65535 {
		return nil, fmt.Errorf("web: invalid port %d", port)
	}

	listener, err := listenLoopback(port)
	if err != nil {
		return nil, err
	}

	var token string
	if !noToken {
		token, err = newToken()
		if err != nil {
			_ = listener.Close()
			return nil, fmt.Errorf("web: generate token: %w", err)
		}
	}

	assets, err := fs.Sub(assetsFS, "assets")
	if err != nil {
		_ = listener.Close()
		return nil, fmt.Errorf("web: load assets: %w", err)
	}

	s := &Server{
		backend:     backend,
		listener:    listener,
		mux:         http.NewServeMux(),
		noToken:     noToken,
		token:       token,
		cookieName:  webCookieNameFor(listener.Addr()),
		hub:         newEventHub(),
		pending:     make(map[string]permission.PermissionRequest),
		runs:        make(map[string]*v1Run),
		idempotency: make(map[string]v1IdempotencyRecord),
	}
	s.httpServer = &http.Server{
		Handler:           s,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	s.ctx, s.cancel = context.WithCancel(ctx)

	fileServer := http.StripPrefix("/assets/", http.FileServer(http.FS(assets)))
	s.mux.Handle("GET /assets/", fileServer)
	s.mux.HandleFunc("GET /api/health", s.handleHealth)
	s.mux.HandleFunc("GET /api/state", s.handleState)
	s.mux.HandleFunc("GET /api/sessions", s.handleSessions)
	s.mux.HandleFunc("POST /api/sessions", s.handleCreateSession)
	s.mux.HandleFunc("POST /api/sessions/{id}/select", s.handleSelectSession)
	s.mux.HandleFunc("GET /api/events", s.handleEvents)
	s.mux.HandleFunc("POST /api/prompt", s.handlePrompt)
	s.mux.HandleFunc("POST /api/cancel", s.handleCancel)
	s.mux.HandleFunc("POST /api/autonomous", s.handleAutonomous)
	s.mux.HandleFunc("GET /api/routines", s.handleRoutines)
	s.mux.HandleFunc("POST /api/permissions/{id}", s.handlePermission)
	s.mux.HandleFunc("GET /", s.handleIndex)
	s.registerV1Routes()

	s.wg.Add(2)
	go func() {
		defer s.wg.Done()
		s.runEvents()
	}()
	go func() {
		defer s.wg.Done()
		if err := s.httpServer.Serve(s.listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("Web server stopped unexpectedly", "error", err)
		}
	}()

	slog.Info("Web mirror listening", "address", s.listener.Addr().String())
	return s, nil
}

func listenLoopback(port int) (net.Listener, error) {
	for candidate := port; candidate <= 65535; candidate++ {
		listener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(candidate)))
		if err == nil {
			if candidate != port {
				slog.Info("Web mirror port in use; using next available port", "requested_port", port, "port", candidate)
			}
			return listener, nil
		}
		if !errors.Is(err, syscall.EADDRINUSE) {
			return nil, fmt.Errorf("web: listen on 127.0.0.1:%d: %w", candidate, err)
		}
		if candidate == 65535 {
			return nil, fmt.Errorf("web: no available port at or above %d: %w", port, err)
		}
		slog.Warn("Web mirror port in use; trying next port", "port", candidate)
	}
	return nil, fmt.Errorf("web: no available port at or above %d", port)
}

func (s *Server) URL() string {
	base := "http://" + s.listener.Addr().String() + "/"
	if s.noToken {
		return base
	}
	return base + "?token=" + url.QueryEscape(s.token)
}

func (s *Server) SetTarget(sessionID string) {
	s.targetMu.Lock()
	s.target = sessionID
	s.targetMu.Unlock()

	s.hub.broadcast("session_changed", map[string]string{"session_id": sessionID})
}

func (s *Server) Target() string {
	s.targetMu.RLock()
	defer s.targetMu.RUnlock()
	return s.target
}

func (s *Server) Close() error {
	if s.cancel != nil {
		s.cancel()
	}
	s.hub.close()

	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	err := s.httpServer.Shutdown(ctx)
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	s.wg.Wait()
	if err != nil {
		_ = s.httpServer.Close()
		return fmt.Errorf("web: shutdown: %w", err)
	}
	return nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	frameAncestors := "frame-ancestors 'none'"
	if s.noToken {
		// Tokenless mode is already open to anyone who can reach the port,
		// so allow embedding in any frame.
		frameAncestors = "frame-ancestors *"
	} else {
		w.Header().Set("X-Frame-Options", "DENY")
	}
	w.Header().Set("Content-Security-Policy", "default-src 'self'; base-uri 'none'; form-action 'self'; "+frameAncestors+"; style-src 'self' 'unsafe-inline'; script-src 'self'; img-src 'self' data:; connect-src 'self'")
	if strings.HasPrefix(r.URL.Path, "/api/") {
		w.Header().Set("Cache-Control", "no-store")
	}

	if !s.noToken && !isLoopbackHost(r.Host) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if !s.noToken && r.Method == http.MethodGet && r.URL.Path == "/" {
		if token := r.URL.Query().Get("token"); token != "" {
			if !s.validToken(token) {
				http.Error(w, "invalid token", http.StatusUnauthorized)
				return
			}
			s.setTokenCookie(w)
			http.Redirect(w, r, "/", http.StatusFound)
			return
		}
	}

	if !s.authorized(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead && !s.sameOrigin(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}

	s.mux.ServeHTTP(w, r)
}

func (s *Server) runEvents() {
	events := s.backend.Events(s.ctx)
	for {
		select {
		case <-s.ctx.Done():
			return
		case ev, ok := <-events:
			if !ok {
				return
			}
			s.handleEvent(ev)
		}
	}
}

func (s *Server) handleEvent(ev any) {
	switch e := ev.(type) {
	case pubsub.Event[message.Message]:
		if e.Payload.SessionID != s.Target() {
			return
		}
		s.hub.broadcast("message", map[string]any{
			"event_type": string(e.Type),
			"message":    messageInfoFrom(e.Payload),
		})
	case pubsub.Event[session.Session]:
		if e.Payload.ID != s.Target() {
			return
		}
		s.hub.broadcast("session", map[string]any{
			"event_type": string(e.Type),
			"session":    sessionInfoFrom(e.Payload),
		})
	case pubsub.Event[permission.PermissionRequest]:
		if !s.addPending(e.Payload) {
			return
		}
		if e.Payload.SessionID != s.Target() {
			return
		}
		s.hub.broadcast("permission", map[string]any{
			"event_type": string(e.Type),
			"request":    PermissionInfoFrom(e.Payload),
		})
	case pubsub.Event[permission.PermissionNotification]:
		removed := s.removePendingByToolCall(e.Payload.ToolCallID)
		if !removed {
			return
		}
		s.hub.broadcast("permission_resolved", e.Payload)
	case pubsub.Event[notify.Notification]:
		if e.Payload.SessionID != s.Target() {
			return
		}
		switch e.Payload.Type {
		case notify.TypeStreamDelta, notify.TypeReasoning, notify.TypeToolOutput, notify.TypeAgentResponded:
			return
		}
		s.hub.broadcast("agent", AgentEvent{
			SessionID:    e.Payload.SessionID,
			SessionTitle: e.Payload.SessionTitle,
			Type:         string(e.Payload.Type),
			ProviderID:   e.Payload.ProviderID,
			Activity:     e.Payload.Activity,
		})
	}
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	data, err := assetsFS.ReadFile("assets/index.html")
	if err != nil {
		http.Error(w, "web ui unavailable", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(data)
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	target := s.Target()
	state := State{
		AgentReady:  s.backend.AgentReady(),
		WorkingDir:  s.backend.WorkingDir(),
		Messages:    []MessageInfo{},
		Permissions: s.pendingRequests(),
	}
	state.Provider, state.Model = s.backend.AgentModel()
	state.ContextWindow = s.backend.ContextWindow()
	state.Autonomous = s.backend.AutonomousMode()

	if target != "" {
		sess, err := s.backend.GetSession(r.Context(), target)
		if err != nil {
			writeError(w, http.StatusNotFound, "session not found")
			return
		}
		msgs, err := s.backend.ListMessages(r.Context(), target)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to load messages")
			return
		}
		state.Session = sessionInfoFrom(sess)
		state.Messages = make([]MessageInfo, 0, len(msgs))
		for _, m := range msgs {
			state.Messages = append(state.Messages, messageInfoFrom(m))
		}
		state.Busy = s.backend.IsSessionBusy(target)
	}

	writeJSON(w, http.StatusOK, state)
}

func (s *Server) handleSessions(w http.ResponseWriter, r *http.Request) {
	sessions, err := s.backend.ListSessions(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list sessions")
		return
	}
	infos := make([]*SessionInfo, 0, len(sessions))
	for _, sess := range sessions {
		infos = append(infos, sessionInfoFrom(sess))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"sessions":           infos,
		"current_session_id": s.Target(),
	})
}

func (s *Server) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	sess, err := s.backend.CreateSession(r.Context(), "New Session")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create session")
		return
	}
	s.backend.SelectSession(sess.ID)
	writeJSON(w, http.StatusCreated, sessionInfoFrom(sess))
}

func (s *Server) handleSelectSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "session id is required")
		return
	}
	if _, err := s.backend.GetSession(r.Context(), id); err != nil {
		writeError(w, http.StatusNotFound, "session not found")
		return
	}
	s.backend.SelectSession(id)
	writeJSON(w, http.StatusAccepted, map[string]string{"session_id": id})
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	events, unsubscribe := s.hub.subscribe()
	defer unsubscribe()

	ticker := time.NewTicker(heartbeatInterval)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.ctx.Done():
			return
		case msg, ok := <-events:
			if !ok {
				return
			}
			if _, err := w.Write(msg); err != nil {
				return
			}
			flusher.Flush()
		case <-ticker.C:
			if _, err := io.WriteString(w, "event: ping\ndata: {}\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (s *Server) handlePrompt(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Text string `json:"text"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request")
		return
	}
	text := strings.TrimSpace(req.Text)
	if text == "" {
		writeError(w, http.StatusBadRequest, "prompt is empty")
		return
	}
	target := s.Target()
	if target == "" {
		writeError(w, http.StatusConflict, "no active session")
		return
	}
	if !s.backend.AgentReady() {
		writeError(w, http.StatusServiceUnavailable, "agent is not ready")
		return
	}

	go func() {
		if err := s.backend.Run(s.ctx, target, text); err != nil && !errors.Is(err, context.Canceled) {
			s.hub.broadcast("agent", AgentEvent{
				SessionID: target,
				Type:      string(notify.TypeAgentError),
				Activity:  err.Error(),
			})
		}
	}()

	writeJSON(w, http.StatusAccepted, map[string]bool{"accepted": true})
}

func (s *Server) handleCancel(w http.ResponseWriter, r *http.Request) {
	target := s.Target()
	if target == "" {
		writeError(w, http.StatusConflict, "no active session")
		return
	}
	s.backend.Cancel(target)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleAutonomous(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request")
		return
	}
	target := s.Target()
	if target == "" {
		writeError(w, http.StatusConflict, "no active session")
		return
	}
	if err := s.backend.SetAutonomous(target, req.Enabled); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.hub.broadcast("autonomous", map[string]bool{"enabled": req.Enabled})
	writeJSON(w, http.StatusOK, map[string]bool{"autonomous": req.Enabled})
}

func (s *Server) handleRoutines(w http.ResponseWriter, r *http.Request) {
	routines, state, err := s.backend.Routines()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if routines == nil {
		routines = []scheduler.Routine{}
	}
	if state == nil {
		state = map[string]scheduler.RoutineState{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"path":       scheduler.RoutinesPath(s.backend.WorkingDir()),
		"routines":   routines,
		"state":      state,
		"autonomous": s.backend.AutonomousMode(),
	})
}

func (s *Server) handlePermission(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Action string `json:"action"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request")
		return
	}

	switch req.Action {
	case "allow", "allow_session", "deny":
	default:
		writeError(w, http.StatusBadRequest, "invalid action")
		return
	}

	perm, ok := s.takePending(id, s.Target())
	if !ok {
		writeError(w, http.StatusConflict, "permission request is no longer pending")
		return
	}

	granted, denied := s.applyPermission(perm, req.Action)

	s.hub.broadcast("permission_resolved", permission.PermissionNotification{
		ToolCallID: perm.ToolCallID,
		Granted:    granted,
		Denied:     denied,
	})
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) addPending(p permission.PermissionRequest) bool {
	if p.ID == "" {
		return false
	}
	s.pendingMu.Lock()
	s.pending[p.ID] = p
	s.pendingMu.Unlock()
	return true
}

func (s *Server) takePending(id, sessionID string) (permission.PermissionRequest, bool) {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	perm, ok := s.pending[id]
	if !ok || perm.SessionID != sessionID {
		return permission.PermissionRequest{}, false
	}
	delete(s.pending, id)
	return perm, true
}

func (s *Server) applyPermission(perm permission.PermissionRequest, action string) (bool, bool) {
	switch action {
	case "allow":
		s.backend.PermissionGrant(perm)
		return true, false
	case "allow_session":
		s.backend.PermissionGrantPersistent(perm)
		return true, false
	case "deny":
		s.backend.PermissionDeny(perm)
		return false, true
	}
	return false, false
}

func (s *Server) pendingRequests() []PermissionInfo {
	s.targetMu.RLock()
	defer s.targetMu.RUnlock()
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	out := make([]PermissionInfo, 0, len(s.pending))
	for _, p := range s.pending {
		if p.SessionID == s.target {
			out = append(out, PermissionInfoFrom(p))
		}
	}
	return out
}

func (s *Server) removePendingByToolCall(toolCallID string) bool {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	for id, p := range s.pending {
		if p.ToolCallID == toolCallID {
			delete(s.pending, id)
			return true
		}
	}
	return false
}

func webCookieNameFor(addr net.Addr) string {
	if tcp, ok := addr.(*net.TCPAddr); ok {
		return fmt.Sprintf("%s_%d", webCookieName, tcp.Port)
	}
	return webCookieName
}

func (s *Server) authorized(r *http.Request) bool {
	if s.noToken {
		return true
	}
	if token, err := r.Cookie(s.cookieName); err == nil && s.validToken(token.Value) {
		return true
	}
	if token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "); token != "" && s.validToken(token) {
		return true
	}
	return false
}

func (s *Server) validToken(token string) bool {
	return subtle.ConstantTimeCompare([]byte(token), []byte(s.token)) == 1
}

func (s *Server) setTokenCookie(w http.ResponseWriter) {
	if s.noToken {
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     s.cookieName,
		Value:    s.token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
}

func (s *Server) sameOrigin(r *http.Request) bool {
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || u.Host != r.Host {
			return false
		}
		if !s.noToken && !isLoopbackHost(u.Host) {
			return false
		}
	}
	switch r.Header.Get("Sec-Fetch-Site") {
	case "", "same-origin", "none":
		return true
	default:
		return false
	}
}

func isLoopbackHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func newToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBody)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	return dec.Decode(dst)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

type eventHub struct {
	mu     sync.RWMutex
	subs   map[chan []byte]struct{}
	closed bool
}

func newEventHub() *eventHub {
	return &eventHub{subs: make(map[chan []byte]struct{})}
}

func (h *eventHub) subscribe() (<-chan []byte, func()) {
	ch := make(chan []byte, eventBufferSize)
	h.mu.Lock()
	if h.closed {
		close(ch)
		h.mu.Unlock()
		return ch, func() {}
	}
	h.subs[ch] = struct{}{}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		if _, ok := h.subs[ch]; ok {
			delete(h.subs, ch)
			close(ch)
		}
		h.mu.Unlock()
	}
}

func (h *eventHub) broadcast(event string, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		slog.Error("Failed to marshal web event", "event", event, "error", err)
		return
	}
	msg := make([]byte, 0, len(event)+len(data)+16)
	msg = append(msg, "event: "...)
	msg = append(msg, event...)
	msg = append(msg, "\ndata: "...)
	msg = append(msg, data...)
	msg = append(msg, "\n\n"...)

	h.mu.RLock()
	defer h.mu.RUnlock()
	for ch := range h.subs {
		select {
		case ch <- msg:
		default:
			slog.Warn("Web event buffer full; dropping event", "event", event)
		}
	}
}

func (h *eventHub) close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	h.closed = true
	for ch := range h.subs {
		delete(h.subs, ch)
		close(ch)
	}
}
