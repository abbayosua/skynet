package web

import (
	"encoding/base64"
	"unicode/utf8"

	"github.com/abbayosua/skynet/internal/message"
	"github.com/abbayosua/skynet/internal/permission"
	"github.com/abbayosua/skynet/internal/session"
)

const (
	maxTextPartBytes = 512 << 10
	maxDataPartBytes = 2 << 20
)

type State struct {
	Session       *SessionInfo     `json:"session"`
	Messages      []MessageInfo    `json:"messages"`
	Permissions   []PermissionInfo `json:"permissions"`
	Busy          bool             `json:"busy"`
	AgentReady    bool             `json:"agent_ready"`
	Autonomous    bool             `json:"autonomous"`
	Provider      string           `json:"provider,omitempty"`
	Model         string           `json:"model,omitempty"`
	ContextWindow int64            `json:"context_window,omitempty"`
	WorkingDir    string           `json:"working_dir,omitempty"`
}

type SessionInfo struct {
	ID               string         `json:"id"`
	ParentSessionID  string         `json:"parent_session_id,omitempty"`
	Title            string         `json:"title"`
	MessageCount     int64          `json:"message_count"`
	PromptTokens     int64          `json:"prompt_tokens"`
	CompletionTokens int64          `json:"completion_tokens"`
	Cost             float64        `json:"cost"`
	Todos            []session.Todo `json:"todos"`
	CreatedAt        int64          `json:"created_at"`
	UpdatedAt        int64          `json:"updated_at"`
}

type MessageInfo struct {
	ID               string     `json:"id"`
	SessionID        string     `json:"session_id"`
	Role             string     `json:"role"`
	Model            string     `json:"model,omitempty"`
	Provider         string     `json:"provider,omitempty"`
	CreatedAt        int64      `json:"created_at"`
	UpdatedAt        int64      `json:"updated_at"`
	IsSummaryMessage bool       `json:"is_summary_message,omitempty"`
	Parts            []PartInfo `json:"parts"`
}

type PartInfo struct {
	Type             string `json:"type"`
	Text             string `json:"text,omitempty"`
	HTML             string `json:"html,omitempty"`
	Thinking         string `json:"thinking,omitempty"`
	Signature        string `json:"signature,omitempty"`
	StartedAt        int64  `json:"started_at,omitempty"`
	FinishedAt       int64  `json:"finished_at,omitempty"`
	ID               string `json:"id,omitempty"`
	Name             string `json:"name,omitempty"`
	Input            string `json:"input,omitempty"`
	ProviderExecuted bool   `json:"provider_executed,omitempty"`
	Finished         bool   `json:"finished,omitempty"`
	ToolCallID       string `json:"tool_call_id,omitempty"`
	Content          string `json:"content,omitempty"`
	Data             string `json:"data,omitempty"`
	MIMEType         string `json:"mime_type,omitempty"`
	Metadata         string `json:"metadata,omitempty"`
	IsError          bool   `json:"is_error,omitempty"`
	URL              string `json:"url,omitempty"`
	Detail           string `json:"detail,omitempty"`
	Path             string `json:"path,omitempty"`
	Reason           string `json:"reason,omitempty"`
	Message          string `json:"message,omitempty"`
	Details          string `json:"details,omitempty"`
	Time             int64  `json:"time,omitempty"`
	Truncated        bool   `json:"truncated,omitempty"`
}

type AgentEvent struct {
	SessionID    string `json:"session_id,omitempty"`
	SessionTitle string `json:"session_title,omitempty"`
	Type         string `json:"type"`
	ProviderID   string `json:"provider_id,omitempty"`
	Activity     string `json:"activity,omitempty"`
}

type PermissionInfo struct {
	ID          string `json:"id"`
	SessionID   string `json:"session_id"`
	ToolCallID  string `json:"tool_call_id"`
	ToolName    string `json:"tool_name"`
	Description string `json:"description"`
	Action      string `json:"action"`
	Params      any    `json:"params"`
	Path        string `json:"path"`
}

func sessionInfoFrom(s session.Session) *SessionInfo {
	todos := s.Todos
	if todos == nil {
		todos = []session.Todo{}
	}
	return &SessionInfo{
		ID:               s.ID,
		ParentSessionID:  s.ParentSessionID,
		Title:            s.Title,
		MessageCount:     s.MessageCount,
		PromptTokens:     s.PromptTokens,
		CompletionTokens: s.CompletionTokens,
		Cost:             s.Cost,
		Todos:            todos,
		CreatedAt:        s.CreatedAt,
		UpdatedAt:        s.UpdatedAt,
	}
}

func messageInfoFrom(m message.Message) MessageInfo {
	info := MessageInfo{
		ID:               m.ID,
		SessionID:        m.SessionID,
		Role:             string(m.Role),
		Model:            m.Model,
		Provider:         m.Provider,
		CreatedAt:        m.CreatedAt,
		UpdatedAt:        m.UpdatedAt,
		IsSummaryMessage: m.IsSummaryMessage,
	}
	for _, p := range m.Parts {
		switch v := p.(type) {
		case message.TextContent:
			text, truncated := truncateText(v.Text, maxTextPartBytes)
			info.Parts = append(info.Parts, PartInfo{
				Type:      "text",
				Text:      text,
				HTML:      renderMarkdown(text),
				Truncated: truncated,
			})
		case message.ReasoningContent:
			text, truncated := truncateText(v.Thinking, maxTextPartBytes)
			info.Parts = append(info.Parts, PartInfo{
				Type:       "reasoning",
				Thinking:   text,
				Signature:  v.Signature,
				StartedAt:  v.StartedAt,
				FinishedAt: v.FinishedAt,
				Truncated:  truncated,
			})
		case message.ToolCall:
			input, inputTruncated := truncateText(v.Input, maxTextPartBytes)
			info.Parts = append(info.Parts, PartInfo{
				Type:             "tool_call",
				ID:               v.ID,
				Name:             v.Name,
				Input:            input,
				ProviderExecuted: v.ProviderExecuted,
				Finished:         v.Finished,
				Truncated:        inputTruncated,
			})
		case message.ToolResult:
			content, contentTruncated := truncateText(v.Content, maxTextPartBytes)
			data, dataTruncated := truncateText(v.Data, maxTextPartBytes)
			info.Parts = append(info.Parts, PartInfo{
				Type:       "tool_result",
				ToolCallID: v.ToolCallID,
				Name:       v.Name,
				Content:    content,
				Data:       data,
				MIMEType:   v.MIMEType,
				Metadata:   v.Metadata,
				IsError:    v.IsError,
				Truncated:  contentTruncated || dataTruncated,
			})
		case message.Finish:
			info.Parts = append(info.Parts, PartInfo{
				Type:    "finish",
				Reason:  string(v.Reason),
				Time:    v.Time,
				Message: v.Message,
				Details: v.Details,
			})
		case message.ImageURLContent:
			info.Parts = append(info.Parts, PartInfo{
				Type:   "image_url",
				URL:    v.URL,
				Detail: v.Detail,
			})
		case message.BinaryContent:
			part := PartInfo{
				Type:     "binary",
				Path:     v.Path,
				MIMEType: v.MIMEType,
			}
			if len(v.Data) > maxDataPartBytes {
				part.Truncated = true
			} else {
				part.Data = base64.StdEncoding.EncodeToString(v.Data)
			}
			info.Parts = append(info.Parts, part)
		}
	}
	if info.Parts == nil {
		info.Parts = []PartInfo{}
	}
	return info
}

func PermissionInfoFrom(p permission.PermissionRequest) PermissionInfo {
	return PermissionInfo{
		ID:          p.ID,
		SessionID:   p.SessionID,
		ToolCallID:  p.ToolCallID,
		ToolName:    p.ToolName,
		Description: p.Description,
		Action:      p.Action,
		Params:      p.Params,
		Path:        p.Path,
	}
}

func truncateText(s string, max int) (string, bool) {
	if len(s) <= max {
		return s, false
	}
	for max > 0 && !utf8.RuneStart(s[max]) {
		max--
	}
	return s[:max], true
}
