package web

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/abbayosua/skynet/internal/message"
	"github.com/abbayosua/skynet/internal/permission"
	"github.com/abbayosua/skynet/internal/session"
)

// This file implements the machine-facing v1 API. Unlike the web mirror
// endpoints, which return a full snapshot of the target session, the v1 API
// is addressed per session and returns only deltas and run results, so an
// external agent never has to ingest the whole context window. It is served
// by the same server process as the web mirror and attaches to the running
// TUI through the shared backend.

const (
	maxV1WaitSeconds   = 55
	defaultV1MsgLimit  = 50
	maxV1MsgLimit      = 200
	v1RunStatusRunning = "running"
	v1RunStatusWaiting = "waiting_permission"
	v1RunStatusDone    = "done"
	v1RunStatusError   = "error"
	v1RunStatusCancel  = "cancelled"
)

type v1ErrorBody struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable,omitempty"`
}

func writeV1Error(w http.ResponseWriter, status int, code, msg string, retryable bool) {
	writeJSON(w, status, map[string]any{
		"error": v1ErrorBody{Code: code, Message: msg, Retryable: retryable},
	})
}

type v1Context struct {
	Used    int64 `json:"used"`
	Limit   int64 `json:"limit"`
	Percent int   `json:"percent"`
}

func (s *Server) v1ContextOf(sess session.Session) v1Context {
	used := sess.PromptTokens + sess.CompletionTokens
	limit := s.backend.ContextWindow()
	out := v1Context{Used: used, Limit: limit}
	if limit > 0 {
		out.Percent = int(used * 100 / limit)
		if out.Percent > 100 {
			out.Percent = 100
		}
	}
	return out
}

type v1Session struct {
	*SessionInfo
	Busy    bool      `json:"busy"`
	Context v1Context `json:"context"`
}

func (s *Server) v1SessionOf(sess session.Session) v1Session {
	return v1Session{
		SessionInfo: sessionInfoFrom(sess),
		Busy:        s.backend.IsSessionBusy(sess.ID),
		Context:     s.v1ContextOf(sess),
	}
}

type v1ToolRef struct {
	ToolCallID string `json:"tool_call_id,omitempty"`
	Name       string `json:"name"`
	Status     string `json:"status"`
}

type v1Usage struct {
	PromptTokens     int64   `json:"prompt_tokens"`
	CompletionTokens int64   `json:"completion_tokens"`
	Cost             float64 `json:"cost"`
}

type v1Run struct {
	mu             sync.Mutex
	id             string
	sessionID      string
	status         string
	text           string
	finishReason   string
	tools          []v1ToolRef
	usage          *v1Usage
	cursor         int64
	errText        string
	cancelWanted   bool
	startedAt      int64
	finishedAt     int64
	doneCh         chan struct{}
	beforeIDs      map[string]bool
	beforeSession  session.Session
	idempotencyKey string
}

type v1RunView struct {
	RunID        string           `json:"run_id"`
	SessionID    string           `json:"session_id"`
	Status       string           `json:"status"`
	Text         string           `json:"text,omitempty"`
	FinishReason string           `json:"finish_reason,omitempty"`
	Tools        []v1ToolRef      `json:"tools,omitempty"`
	Usage        *v1Usage         `json:"usage,omitempty"`
	Context      *v1Context       `json:"context,omitempty"`
	Cursor       int64            `json:"cursor"`
	Error        string           `json:"error,omitempty"`
	Permissions  []PermissionInfo `json:"permissions,omitempty"`
	StartedAt    int64            `json:"started_at"`
	FinishedAt   int64            `json:"finished_at,omitempty"`
}

func (s *Server) registerV1Routes() {
	s.mux.HandleFunc("GET /api/v1/sessions", s.handleV1ListSessions)
	s.mux.HandleFunc("POST /api/v1/sessions", s.handleV1CreateSession)
	s.mux.HandleFunc("GET /api/v1/sessions/{id}", s.handleV1GetSession)
	s.mux.HandleFunc("GET /api/v1/sessions/{id}/messages", s.handleV1ListMessages)
	s.mux.HandleFunc("POST /api/v1/sessions/{id}/prompt", s.handleV1Prompt)
	s.mux.HandleFunc("GET /api/v1/runs/{run_id}", s.handleV1GetRun)
	s.mux.HandleFunc("POST /api/v1/runs/{run_id}/cancel", s.handleV1CancelRun)
	s.mux.HandleFunc("POST /api/v1/runs/{run_id}/permissions/{perm_id}",
		s.handleV1AnswerPermission)
}

func (s *Server) handleV1ListSessions(w http.ResponseWriter, r *http.Request) {
	sessions, err := s.backend.ListSessions(r.Context())
	if err != nil {
		writeV1Error(w, http.StatusInternalServerError, "list_failed",
			"failed to list sessions", true)
		return
	}
	out := make([]v1Session, 0, len(sessions))
	for _, sess := range sessions {
		out = append(out, s.v1SessionOf(sess))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"sessions":           out,
		"current_session_id": s.Target(),
	})
}

func (s *Server) handleV1CreateSession(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Title  string `json:"title"`
		Follow bool   `json:"follow"`
	}
	if r.ContentLength != 0 {
		if err := decodeJSON(w, r, &req); err != nil {
			writeV1Error(w, http.StatusBadRequest, "invalid_request",
				"invalid request body", false)
			return
		}
	}
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = "New Session"
	}
	sess, err := s.backend.CreateSession(r.Context(), title)
	if err != nil {
		writeV1Error(w, http.StatusInternalServerError, "create_failed",
			"failed to create session", true)
		return
	}
	if req.Follow {
		s.backend.SelectSession(sess.ID)
	}
	writeJSON(w, http.StatusCreated, s.v1SessionOf(sess))
}

func (s *Server) handleV1GetSession(w http.ResponseWriter, r *http.Request) {
	sess, err := s.backend.GetSession(r.Context(), r.PathValue("id"))
	if err != nil {
		writeV1Error(w, http.StatusNotFound, "not_found", "session not found", false)
		return
	}
	writeJSON(w, http.StatusOK, s.v1SessionOf(sess))
}

type v1Message struct {
	Seq       int64       `json:"seq"`
	ID        string      `json:"id"`
	Role      string      `json:"role"`
	Model     string      `json:"model,omitempty"`
	CreatedAt int64       `json:"created_at"`
	Text      string      `json:"text,omitempty"`
	Tools     []v1ToolRef `json:"tools,omitempty"`
	Reason    string      `json:"reason,omitempty"`
}

func v1ToolsOf(m message.Message) []v1ToolRef {
	var out []v1ToolRef
	byID := map[string]int{}
	for _, p := range m.Parts {
		switch v := p.(type) {
		case message.ToolCall:
			status := "running"
			if v.Finished {
				status = "ok"
			}
			byID[v.ID] = len(out)
			out = append(out, v1ToolRef{
				ToolCallID: v.ID, Name: v.Name, Status: status,
			})
		case message.ToolResult:
			if v.IsError {
				if idx, ok := byID[v.ToolCallID]; ok {
					out[idx].Status = "error"
				} else {
					out = append(out, v1ToolRef{
						ToolCallID: v.ToolCallID, Name: v.Name, Status: "error",
					})
				}
			}
		}
	}
	return out
}

func v1TextOf(m message.Message) string {
	var parts []string
	for _, p := range m.Parts {
		if v, ok := p.(message.TextContent); ok && v.Text != "" {
			parts = append(parts, v.Text)
		}
	}
	return strings.Join(parts, "\n\n")
}

func v1MessageOf(seq int64, m message.Message, kinds map[string]bool) v1Message {
	out := v1Message{
		Seq: seq, ID: m.ID, Role: string(m.Role), Model: m.Model,
		CreatedAt: m.CreatedAt,
	}
	if kinds["text"] || kinds["full"] {
		out.Text = v1TextOf(m)
	}
	if kinds["tools"] || kinds["full"] {
		out.Tools = v1ToolsOf(m)
	}
	for _, p := range m.Parts {
		if v, ok := p.(message.Finish); ok {
			out.Reason = string(v.Reason)
		}
	}
	return out
}

func (s *Server) handleV1ListMessages(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.backend.GetSession(r.Context(), id); err != nil {
		writeV1Error(w, http.StatusNotFound, "not_found", "session not found", false)
		return
	}
	msgs, err := s.backend.ListMessages(r.Context(), id)
	if err != nil {
		writeV1Error(w, http.StatusInternalServerError, "list_failed",
			"failed to load messages", true)
		return
	}

	after := int64(0)
	if raw := r.URL.Query().Get("after"); raw != "" {
		after, err = strconv.ParseInt(raw, 10, 64)
		if err != nil || after < 0 {
			writeV1Error(w, http.StatusBadRequest, "invalid_request",
				"invalid after cursor", false)
			return
		}
	}
	limit := defaultV1MsgLimit
	if raw := r.URL.Query().Get("limit"); raw != "" {
		parsed, perr := strconv.Atoi(raw)
		if perr != nil || parsed < 1 {
			writeV1Error(w, http.StatusBadRequest, "invalid_request",
				"invalid limit", false)
			return
		}
		limit = parsed
	}
	if limit > maxV1MsgLimit {
		limit = maxV1MsgLimit
	}

	kinds := map[string]bool{"text": true}
	if raw := r.URL.Query().Get("kinds"); raw != "" {
		kinds = map[string]bool{}
		for _, k := range strings.Split(raw, ",") {
			kinds[strings.TrimSpace(k)] = true
		}
	}

	start := int(after)
	if start > len(msgs) {
		start = len(msgs)
	}
	end := start + limit
	if end > len(msgs) {
		end = len(msgs)
	}
	out := make([]v1Message, 0, end-start)
	for i := start; i < end; i++ {
		out = append(out, v1MessageOf(int64(i+1), msgs[i], kinds))
	}
	cursor := after
	if len(out) > 0 {
		cursor = out[len(out)-1].Seq
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"session_id": id,
		"messages":   out,
		"cursor":     cursor,
		"total":      len(msgs),
	})
}

type v1PromptRequest struct {
	Text           string `json:"text"`
	WaitSeconds    int    `json:"wait_s"`
	Follow         bool   `json:"follow"`
	IdempotencyKey string `json:"idempotency_key"`
}

func v1TextHash(sessionID, text string) string {
	sum := sha256.Sum256([]byte(sessionID + "\x00" + text))
	return hex.EncodeToString(sum[:])
}

func (s *Server) handleV1Prompt(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req v1PromptRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeV1Error(w, http.StatusBadRequest, "invalid_request",
			"invalid request body", false)
		return
	}
	req.Text = strings.TrimSpace(req.Text)
	if req.Text == "" {
		writeV1Error(w, http.StatusBadRequest, "invalid_request",
			"prompt text is empty", false)
		return
	}
	if key := r.Header.Get("Idempotency-Key"); key != "" {
		req.IdempotencyKey = key
	}
	if req.WaitSeconds < 0 {
		req.WaitSeconds = 0
	}
	if req.WaitSeconds > maxV1WaitSeconds {
		req.WaitSeconds = maxV1WaitSeconds
	}

	sess, err := s.backend.GetSession(r.Context(), id)
	if err != nil {
		writeV1Error(w, http.StatusNotFound, "not_found", "session not found", false)
		return
	}
	if !s.backend.AgentReady() {
		writeV1Error(w, http.StatusServiceUnavailable, "agent_not_ready",
			"agent is not ready", true)
		return
	}

	hash := v1TextHash(id, req.Text)
	if req.IdempotencyKey != "" {
		if existing, code := s.idempotentRun(req.IdempotencyKey, hash); existing != nil {
			writeJSON(w, http.StatusOK, s.v1RunView(r.Context(), existing))
			return
		} else if code != "" {
			writeV1Error(w, http.StatusConflict, code,
				"idempotency key reused with a different prompt", false)
			return
		}
	}

	if s.backend.IsSessionBusy(id) || s.activeRunForSession(id) != nil {
		writeV1Error(w, http.StatusConflict, "session_busy",
			"session already has an active run", true)
		return
	}

	before, err := s.backend.ListMessages(r.Context(), id)
	if err != nil {
		writeV1Error(w, http.StatusInternalServerError, "list_failed",
			"failed to load messages", true)
		return
	}
	beforeIDs := make(map[string]bool, len(before))
	for _, m := range before {
		beforeIDs[m.ID] = true
	}

	run := &v1Run{
		id:             newRunID(),
		sessionID:      id,
		status:         v1RunStatusRunning,
		startedAt:      time.Now().Unix(),
		doneCh:         make(chan struct{}),
		beforeIDs:      beforeIDs,
		beforeSession:  sess,
		tools:          []v1ToolRef{},
		idempotencyKey: req.IdempotencyKey,
	}
	s.registerRun(run, hash)
	if req.Follow {
		s.backend.SelectSession(id)
	}

	go s.executeV1Run(run, req.Text)

	status := http.StatusAccepted
	if req.WaitSeconds > 0 {
		timer := time.NewTimer(time.Duration(req.WaitSeconds) * time.Second)
		select {
		case <-run.doneCh:
			timer.Stop()
			status = http.StatusOK
		case <-timer.C:
		case <-r.Context().Done():
			timer.Stop()
		}
	}
	writeJSON(w, status, s.v1RunView(r.Context(), run))
}

func newRunID() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	return hex.EncodeToString(buf)
}

type v1IdempotencyRecord struct {
	runID     string
	textHash  string
	sessionID string
}

func (s *Server) registerRun(run *v1Run, textHash string) {
	s.runsMu.Lock()
	defer s.runsMu.Unlock()
	if s.runs == nil {
		s.runs = map[string]*v1Run{}
	}
	if s.idempotency == nil {
		s.idempotency = map[string]v1IdempotencyRecord{}
	}
	s.runs[run.id] = run
	if run.idempotencyKey != "" {
		s.idempotency[run.idempotencyKey] = v1IdempotencyRecord{
			runID: run.id, textHash: textHash, sessionID: run.sessionID,
		}
	}
}

func (s *Server) getRun(runID string) *v1Run {
	s.runsMu.Lock()
	defer s.runsMu.Unlock()
	return s.runs[runID]
}

func (s *Server) activeRunForSession(sessionID string) *v1Run {
	s.runsMu.Lock()
	defer s.runsMu.Unlock()
	for _, run := range s.runs {
		run.mu.Lock()
		active := run.status == v1RunStatusRunning && run.sessionID == sessionID
		run.mu.Unlock()
		if active {
			return run
		}
	}
	return nil
}

func (s *Server) idempotentRun(key, textHash string) (*v1Run, string) {
	s.runsMu.Lock()
	defer s.runsMu.Unlock()
	rec, ok := s.idempotency[key]
	if !ok {
		return nil, ""
	}
	if rec.textHash != textHash {
		return nil, "idempotency_conflict"
	}
	return s.runs[rec.runID], ""
}

func (s *Server) executeV1Run(run *v1Run, text string) {
	defer close(run.doneCh)

	runErr := s.backend.Run(s.ctx, run.sessionID, text)

	ctx := context.Background()
	var newMsgs []message.Message
	if msgs, err := s.backend.ListMessages(ctx, run.sessionID); err == nil {
		for _, m := range msgs {
			if !run.beforeIDs[m.ID] {
				newMsgs = append(newMsgs, m)
			}
		}
	}

	var texts []string
	toolsByID := map[string]int{}
	var tools []v1ToolRef
	finishReason := ""
	for _, m := range newMsgs {
		if m.Role == message.Assistant {
			if t := v1TextOf(m); t != "" {
				texts = append(texts, t)
			}
		}
		for _, ref := range v1ToolsOf(m) {
			if idx, ok := toolsByID[ref.ToolCallID]; ok && ref.ToolCallID != "" {
				if ref.Status == "error" {
					tools[idx].Status = "error"
				}
				continue
			}
			if ref.ToolCallID != "" {
				toolsByID[ref.ToolCallID] = len(tools)
			}
			tools = append(tools, ref)
		}
		for _, p := range m.Parts {
			if v, ok := p.(message.Finish); ok {
				finishReason = string(v.Reason)
			}
		}
	}

	var usage *v1Usage
	cursor := int64(len(run.beforeIDs))
	if after, err := s.backend.GetSession(ctx, run.sessionID); err == nil {
		usage = &v1Usage{
			PromptTokens:     nonNeg(after.PromptTokens - run.beforeSession.PromptTokens),
			CompletionTokens: nonNeg(after.CompletionTokens - run.beforeSession.CompletionTokens),
			Cost:             nonNegFloat(after.Cost - run.beforeSession.Cost),
		}
		if after.MessageCount > 0 {
			cursor = after.MessageCount
		}
	}
	if len(newMsgs) > 0 {
		if total := int64(len(run.beforeIDs) + len(newMsgs)); total > cursor {
			cursor = total
		}
	}
	if tools == nil {
		tools = []v1ToolRef{}
	}

	run.mu.Lock()
	defer run.mu.Unlock()
	run.text = strings.Join(texts, "\n\n")
	run.tools = tools
	run.finishReason = finishReason
	run.usage = usage
	run.cursor = cursor
	run.finishedAt = time.Now().Unix()
	switch {
	case runErr == nil:
		run.status = v1RunStatusDone
	case run.cancelWanted || errors.Is(runErr, context.Canceled):
		run.status = v1RunStatusCancel
		run.errText = "run cancelled"
	default:
		run.status = v1RunStatusError
		run.errText = runErr.Error()
	}
}

func nonNeg(v int64) int64 {
	if v < 0 {
		return 0
	}
	return v
}

func nonNegFloat(v float64) float64 {
	if v < 0 {
		return 0
	}
	return v
}

func (s *Server) v1RunView(ctx context.Context, run *v1Run) v1RunView {
	run.mu.Lock()
	status := run.status
	view := v1RunView{
		RunID:        run.id,
		SessionID:    run.sessionID,
		Status:       status,
		Text:         run.text,
		FinishReason: run.finishReason,
		Tools:        append([]v1ToolRef(nil), run.tools...),
		Usage:        run.usage,
		Cursor:       run.cursor,
		Error:        run.errText,
		StartedAt:    run.startedAt,
		FinishedAt:   run.finishedAt,
	}
	sessionID := run.sessionID
	run.mu.Unlock()

	if status == v1RunStatusRunning {
		if perms := s.pendingForSession(sessionID); len(perms) > 0 {
			view.Status = v1RunStatusWaiting
			view.Permissions = perms
		}
	}
	if sess, err := s.backend.GetSession(ctx, sessionID); err == nil {
		c := s.v1ContextOf(sess)
		view.Context = &c
		if view.Cursor == 0 {
			view.Cursor = sess.MessageCount
		}
	}
	if view.Tools == nil {
		view.Tools = []v1ToolRef{}
	}
	return view
}

func (s *Server) handleV1GetRun(w http.ResponseWriter, r *http.Request) {
	run := s.getRun(r.PathValue("run_id"))
	if run == nil {
		writeV1Error(w, http.StatusNotFound, "not_found", "run not found", false)
		return
	}
	writeJSON(w, http.StatusOK, s.v1RunView(r.Context(), run))
}

func (s *Server) handleV1CancelRun(w http.ResponseWriter, r *http.Request) {
	run := s.getRun(r.PathValue("run_id"))
	if run == nil {
		writeV1Error(w, http.StatusNotFound, "not_found", "run not found", false)
		return
	}
	run.mu.Lock()
	finished := run.status != v1RunStatusRunning
	if !finished {
		run.cancelWanted = true
	}
	sessionID := run.sessionID
	run.mu.Unlock()
	if finished {
		writeV1Error(w, http.StatusConflict, "run_finished",
			"run has already finished", false)
		return
	}
	s.backend.Cancel(sessionID)
	writeJSON(w, http.StatusAccepted, s.v1RunView(r.Context(), run))
}

func (s *Server) handleV1AnswerPermission(w http.ResponseWriter, r *http.Request) {
	run := s.getRun(r.PathValue("run_id"))
	if run == nil {
		writeV1Error(w, http.StatusNotFound, "not_found", "run not found", false)
		return
	}
	var req struct {
		Action string `json:"action"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeV1Error(w, http.StatusBadRequest, "invalid_request",
			"invalid request body", false)
		return
	}
	switch req.Action {
	case "allow", "allow_session", "deny":
	default:
		writeV1Error(w, http.StatusBadRequest, "invalid_request",
			"invalid action", false)
		return
	}

	perm, ok := s.takePending(r.PathValue("perm_id"), run.sessionID)
	if !ok {
		writeV1Error(w, http.StatusConflict, "already_resolved",
			"permission request is no longer pending", false)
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

func (s *Server) pendingForSession(sessionID string) []PermissionInfo {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	var out []PermissionInfo
	for _, p := range s.pending {
		if p.SessionID == sessionID {
			out = append(out, PermissionInfoFrom(p))
		}
	}
	return out
}
