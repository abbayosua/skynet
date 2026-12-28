package agent

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/abbayosua/skynet/internal/agent/commandcode"
	"github.com/abbayosua/skynet/internal/version"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy"
	"github.com/abbayosua/skynet/internal/agent/hyper"
	"github.com/abbayosua/skynet/internal/agent/notify"
	promptpkg "github.com/abbayosua/skynet/internal/agent/prompt"
	"github.com/abbayosua/skynet/internal/agent/tools"
	"github.com/abbayosua/skynet/internal/config"
	"github.com/abbayosua/skynet/internal/event"
	"github.com/abbayosua/skynet/internal/filetracker"
	"github.com/abbayosua/skynet/internal/history"
	"github.com/abbayosua/skynet/internal/home"
	"github.com/abbayosua/skynet/internal/hooks"
	"github.com/abbayosua/skynet/internal/log"
	"github.com/abbayosua/skynet/internal/lsp"
	"github.com/abbayosua/skynet/internal/message"
	"github.com/abbayosua/skynet/internal/oauth/copilot"
	"github.com/abbayosua/skynet/internal/permission"
	"github.com/abbayosua/skynet/internal/persona"
	"github.com/abbayosua/skynet/internal/pubsub"
	"github.com/abbayosua/skynet/internal/session"
	"github.com/abbayosua/skynet/internal/skills"
	"golang.org/x/sync/errgroup"

	"charm.land/fantasy/providers/anthropic"
	"charm.land/fantasy/providers/azure"
	"charm.land/fantasy/providers/bedrock"
	"charm.land/fantasy/providers/google"
	"charm.land/fantasy/providers/openai"
	"charm.land/fantasy/providers/openaicompat"
	"charm.land/fantasy/providers/openrouter"
	"charm.land/fantasy/providers/vercel"
	openaisdk "github.com/charmbracelet/openai-go/option"
	"github.com/qjebbs/go-jsons"
)

// Coordinator errors.
var (
	errCoderAgentNotConfigured         = errors.New("coder agent not configured")
	errModelProviderNotConfigured      = errors.New("model provider not configured")
	errLargeModelNotSelected           = errors.New("large model not selected")
	errSmallModelNotSelected           = errors.New("small model not selected")
	errLargeModelProviderNotConfigured = errors.New("large model provider not configured")
	errSmallModelProviderNotConfigured = errors.New("small model provider not configured")
	errLargeModelNotFound              = errors.New("large model not found in provider config")
	errSmallModelNotFound              = errors.New("small model not found in provider config")
)

// Copilot models that use the Responses API instead of Chat Completions.
var copilotResponsesModels = map[string]bool{
	"gpt-5.2":       true,
	"gpt-5.2-codex": true,
	"gpt-5.3-codex": true,
	"gpt-5.4-mini":  true,
	"gpt-5-mini":    true,
}

type Coordinator interface {
	// INFO: (kujtim) this is not used yet we will use this when we have multiple agents
	// SetMainAgent(string)
	Run(ctx context.Context, sessionID, prompt string, attachments ...message.Attachment) (*fantasy.AgentResult, error)
	Advise(ctx context.Context, sessionID, question string) error
	Cancel(sessionID string)
	CancelAll()
	IsSessionBusy(sessionID string) bool
	IsBusy() bool
	QueuedPrompts(sessionID string) int
	QueuedPromptsList(sessionID string) []string
	ClearQueue(sessionID string)
	Summarize(context.Context, string) error
	Model() Model
	UpdateModels(ctx context.Context) error
	RunAutoPilotGoal(ctx context.Context, sessionID, goal string, maxSteps int, output io.Writer) error
	RunAutoLoop(ctx context.Context, sessionID, mission string, opts AutoLoopOptions, output io.Writer) error
	RunAutoLoopSwarm(ctx context.Context, sessionID, mission string, opts SwarmFastOptions, output io.Writer) error
	// SetAutonomous toggles Autonomous Mode for the given session. Enabling it
	// creates the per-folder persona/rules/routines files if missing and
	// auto-approves permissions for the session.
	SetAutonomous(sessionID string, enabled bool) error
	// AutonomousMode reports whether Autonomous Mode is currently on.
	AutonomousMode() bool
	// AutonomousSessionID returns the session bound to Autonomous Mode.
	AutonomousSessionID() string
	// SetAutonomousExtraRules sets extra rules appended to the autonomous
	// prompt for this process (e.g. passed with --rules).
	SetAutonomousExtraRules(rules string)
	// SetAutoCompactTokens sets the auto-compact threshold for a session.
	// A positive value compacts at an exact token count; zero disables
	// custom compaction for the session (context-window default).
	SetAutoCompactTokens(sessionID string, tokens int64)
	// AutoCompactTokens returns the custom threshold for a session, or
	// zero when disabled (default behavior).
	AutoCompactTokens(sessionID string) int64
}

type coordinator struct {
	cfg         *config.ConfigStore
	sessions    session.Service
	messages    message.Service
	permissions permission.Service
	history     history.Service
	filetracker filetracker.Service
	lspManager  *lsp.Manager
	notify      pubsub.Publisher[notify.Notification]

	currentAgent SessionAgent
	agents       map[string]SessionAgent

	// Skills discovery results (session-start snapshot).
	allSkills    []*skills.Skill // Pre-filter: all discovered after dedup.
	activeSkills []*skills.Skill // Post-filter: active skills only.
	skillTracker *skills.Tracker

	readyWg errgroup.Group

	autonomousMu         sync.RWMutex
	autonomousEnabled    bool
	autonomousSessionID  string
	autonomousExtraRules string
}

func NewCoordinator(
	ctx context.Context,
	cfg *config.ConfigStore,
	sessions session.Service,
	messages message.Service,
	permissions permission.Service,
	history history.Service,
	filetracker filetracker.Service,
	lspManager *lsp.Manager,
	notify pubsub.Publisher[notify.Notification],
) (Coordinator, error) {
	// Discover skills once at session start.
	allSkills, activeSkills := discoverSkills(cfg)
	skillTracker := skills.NewTracker(activeSkills)

	c := &coordinator{
		cfg:          cfg,
		sessions:     sessions,
		messages:     messages,
		permissions:  permissions,
		history:      history,
		filetracker:  filetracker,
		lspManager:   lspManager,
		notify:       notify,
		agents:       make(map[string]SessionAgent),
		allSkills:    allSkills,
		activeSkills: activeSkills,
		skillTracker: skillTracker,
	}

	agentCfg, ok := cfg.Config().Agents[config.AgentCoder]
	if !ok {
		return nil, errCoderAgentNotConfigured
	}

	// TODO: make this dynamic when we support multiple agents
	prompt, err := coderPrompt(promptpkg.WithWorkingDir(c.cfg.WorkingDir()))
	if err != nil {
		return nil, err
	}

	agent, err := c.buildAgent(ctx, prompt, agentCfg, false)
	if err != nil {
		return nil, err
	}
	c.currentAgent = agent
	c.agents[config.AgentCoder] = agent
	return c, nil
}

// Run implements Coordinator.
func (c *coordinator) Run(ctx context.Context, sessionID string, prompt string, attachments ...message.Attachment) (*fantasy.AgentResult, error) {
	if err := c.readyWg.Wait(); err != nil {
		return nil, err
	}

	// refresh models before each run
	if err := c.UpdateModels(ctx); err != nil {
		return nil, fmt.Errorf("failed to update models: %w", err)
	}

	model := c.currentAgent.Model()
	maxTokens := model.CatwalkCfg.DefaultMaxTokens
	if model.ModelCfg.MaxTokens != 0 {
		maxTokens = model.ModelCfg.MaxTokens
	}

	if !model.CatwalkCfg.SupportsImages && attachments != nil {
		// filter out image attachments
		filteredAttachments := make([]message.Attachment, 0, len(attachments))
		for _, att := range attachments {
			if att.IsText() {
				filteredAttachments = append(filteredAttachments, att)
			}
		}
		attachments = filteredAttachments
	}

	providerCfg, ok := c.cfg.Config().Providers.Get(model.ModelCfg.Provider)
	if !ok {
		return nil, errModelProviderNotConfigured
	}

	mergedOptions, temp, topP, topK, freqPenalty, presPenalty := mergeCallOptions(model, providerCfg, sessionID)

	if err := c.refreshTokenIfExpired(ctx, providerCfg); err != nil {
		// NOTE(@andreynering): We don't return here because the event handling to ask the user to reauthenticate
		// depends on the flow below. If refresh fails, proceed with the token we have.
		slog.Error("Failed to refresh OAuth2 token. Proceeding with existing token.", "error", err)
	}

	// Detect /ralph-loop trigger prefix. When set, enables Ralph Loop for
	// this run regardless of config. The prefix is stripped from the prompt.
	// ALSO check the current config for Ralph Loop enabled state (not cached).
	enableRalphLoop := false
	cleanPrompt := prompt
	cfg := c.cfg.Config()
	if cfg != nil && cfg.Options != nil && cfg.Options.RalphLoop != nil && cfg.Options.RalphLoop.Enabled {
		enableRalphLoop = true
	}

	// Rebuild system prompt with current config so Task Planner toggle
	// (and other dynamic options) take effect immediately.
	if cfg != nil && c.currentAgent != nil {
		// Keep the answer_short flag in sync with the config file so
		// toggles from the UI (command palette) apply without restart.
		c.currentAgent.SetAnswerShort(cfg.Options != nil && cfg.Options.AnswerShort)
		if cfg.Options != nil {
			c.currentAgent.SetAnswerShortPrompt(cfg.Options.AnswerShortPrompt)
		}
		if systemPrompt, err := c.buildSystemPrompt(ctx, model.ModelCfg.Provider, model.Model.Model()); err == nil {
			c.currentAgent.SetSystemPrompt(systemPrompt)
		}
	}

	if strings.HasPrefix(strings.TrimSpace(prompt), "/ralph-loop") {
		enableRalphLoop = true
		cleanPrompt = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(prompt), "/ralph-loop"))
	}

	// Handle /answer-short command: toggle the brief-answer directive.
	if strings.HasPrefix(strings.TrimSpace(prompt), "/answer-short") {
		return c.handleAnswerShortCommand(ctx, prompt)
	}

	run := func() (*fantasy.AgentResult, error) {
		return c.currentAgent.Run(ctx, SessionAgentCall{
			SessionID:        sessionID,
			Prompt:           cleanPrompt,
			Attachments:      attachments,
			MaxOutputTokens:  maxTokens,
			ProviderOptions:  mergedOptions,
			Temperature:      temp,
			TopP:             topP,
			TopK:             topK,
			FrequencyPenalty: freqPenalty,
			PresencePenalty:  presPenalty,
			EnableRalphLoop:  enableRalphLoop,
		})
	}
	beforeLoaded := c.skillTracker.LoadedNames()
	result, originalErr := run()
	logTurnSkillUsage(sessionID, prompt, c.activeSkills, c.skillTracker, beforeLoaded)

	if c.isUnauthorized(originalErr) {
		if err := c.retryAfterUnauthorized(ctx, providerCfg); err == nil {
			result, originalErr = run()
			logTurnSkillUsage(sessionID, prompt, c.activeSkills, c.skillTracker, beforeLoaded)
			if originalErr == nil {
				return result, nil
			}
		}
	}

	// Auto-retry transient provider errors (including "Endpoint is
	// unavailable" / "Model is unavailable") up to 30 times with
	// exponential back-off. Fantasy already retries 5xx/429 internally
	// (2 attempts), this outer loop extends it to 30.
	const maxAutoRetries = 30
	for attempt := 1; attempt <= maxAutoRetries; attempt++ {
		if !shouldAutoRetry(originalErr) {
			break
		}
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		delay := autoRetryDelay(originalErr, attempt)
		slog.Warn("Auto retrying provider error",
			"attempt", attempt,
			"max_retries", maxAutoRetries,
			"delay", delay,
			"error", originalErr,
		)
		// Publish activity so TUI spinner shows retry (otherwise looks stuck).
		if c.notify != nil {
			c.notify.Publish(pubsub.UpdatedEvent, notify.Notification{
				Type:     notify.TypeActivityUpdate,
				Activity: fmt.Sprintf("Provider error, retrying %d/%d in %s...", attempt, maxAutoRetries, delay),
			})
		}
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return result, ctx.Err()
		}
		// Clean up last failed turn (user + error assistant) before retry
		// to avoid history pollution and duplicate prompts that require
		// manual retries. See agent.go deduplication as fallback.
		c.cleanupFailedTurn(ctx, sessionID, cleanPrompt)
		result, originalErr = run()
		logTurnSkillUsage(sessionID, prompt, c.activeSkills, c.skillTracker, beforeLoaded)
		if originalErr == nil {
			return result, nil
		}
		if c.isUnauthorized(originalErr) {
			if err := c.retryAfterUnauthorized(ctx, providerCfg); err == nil {
				result, originalErr = run()
				logTurnSkillUsage(sessionID, prompt, c.activeSkills, c.skillTracker, beforeLoaded)
				if originalErr == nil {
					return result, nil
				}
			}
		}
	}

	return result, originalErr
}

// shouldAutoRetry reports whether err is a transient provider error that
// should be retried automatically. It covers IsRetryable (5xx/429/408/409,
// net errors) plus opencode-specific "Endpoint is unavailable" /
// "Model is unavailable" which arrive as 400/404 but are transient.
func shouldAutoRetry(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var providerErr *fantasy.ProviderError
	if errors.As(err, &providerErr) {
		if providerErr.IsRetryable() {
			return true
		}
		msgLower := strings.ToLower(providerErr.Message)
		if strings.Contains(msgLower, "endpoint is unavailable") ||
			strings.Contains(msgLower, "model is unavailable") {
			return true
		}
		if isTransientNetworkMessage(msgLower) {
			return true
		}
	}
	var retryErr *fantasy.RetryError
	if errors.As(err, &retryErr) && len(retryErr.Errors) > 0 {
		return shouldAutoRetry(retryErr.Errors[len(retryErr.Errors)-1])
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	errLower := strings.ToLower(err.Error())
	if strings.Contains(errLower, "endpoint is unavailable") ||
		strings.Contains(errLower, "model is unavailable") {
		return true
	}
	if isTransientNetworkMessage(errLower) {
		return true
	}
	return false
}

func isTransientNetworkMessage(msgLower string) bool {
	transientSubstrings := []string{
		"no such host",
		"dial tcp",
		"connection refused",
		"connection reset",
		"broken pipe",
		"network is unreachable",
		"no route to host",
		"i/o timeout",
		"timeout",
		"client timeout",
		"tls handshake timeout",
		"unexpected eof",
		"eof",
		"lookup",
		"no internet",
		"temporary failure",
		"name resolution",
		"connection timed out",
		"net/http: request canceled",
		"proxyconnect tcp",
		"connection was forcibly closed",
		"connection abort",
		"stream error",
		"transport error",
		"remote error",
		"write: broken pipe",
		"read: connection reset",
	}
	for _, s := range transientSubstrings {
		if strings.Contains(msgLower, s) {
			return true
		}
	}
	return false
}

func (c *coordinator) cleanupFailedTurn(ctx context.Context, sessionID, prompt string) {
	msgs, err := c.messages.List(ctx, sessionID)
	if err != nil || len(msgs) < 2 {
		return
	}
	last := msgs[len(msgs)-1]
	secondLast := msgs[len(msgs)-2]
	if last.Role != message.Assistant || secondLast.Role != message.User {
		return
	}
	if strings.TrimSpace(secondLast.Content().Text) != strings.TrimSpace(prompt) {
		return
	}
	fr := last.FinishReason()
	isError := fr == message.FinishReasonError || fr == message.FinishReasonCanceled || fr == message.FinishReasonUnknown
	if !isError && !strings.Contains(strings.ToLower(last.Content().Text), "provider error") && !strings.Contains(strings.ToLower(last.Content().Text), "error") {
		return
	}
	// Best effort cleanup, ignore errors (e.g. already deleted).
	_ = c.messages.Delete(ctx, last.ID)
	_ = c.messages.Delete(ctx, secondLast.ID)
	slog.Debug("Cleaned up failed turn before retry", "session_id", sessionID)
}

func autoRetryDelay(err error, attempt int) time.Duration {
	// Respect Retry-After headers when present.
	var providerErr *fantasy.ProviderError
	if errors.As(err, &providerErr) && providerErr.ResponseHeaders != nil {
		if v, ok := lookupHeader(providerErr.ResponseHeaders, "retry-after-ms"); ok {
			if ms, err := parseFloatMs(v); err == nil && ms > 0 && ms < 60000 {
				return time.Duration(ms) * time.Millisecond
			}
		}
		if v, ok := lookupHeader(providerErr.ResponseHeaders, "retry-after"); ok {
			if d, err := parseRetryAfterHeader(v); err == nil && d > 0 && d < 60*time.Second {
				return d
			}
		}
	}
	delay := time.Duration(float64(2*time.Second) * math.Pow(1.5, float64(attempt-1)))
	if delay > 30*time.Second {
		delay = 30 * time.Second
	}
	return delay
}

func lookupHeader(headers map[string]string, key string) (string, bool) {
	for k, v := range headers {
		if strings.EqualFold(k, key) {
			return v, true
		}
	}
	return "", false
}

func parseFloatMs(s string) (float64, error) {
	var f float64
	_, err := fmt.Sscanf(strings.TrimSpace(s), "%f", &f)
	return f, err
}

func parseRetryAfterSeconds(s string) (float64, error) {
	var f float64
	_, err := fmt.Sscanf(strings.TrimSpace(s), "%f", &f)
	return f, err
}

func parseRetryAfterHeader(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if f, err := parseFloatMs(s); err == nil {
		return time.Duration(f * float64(time.Second)), nil
	}
	if t, err := time.Parse(time.RFC1123, s); err == nil {
		return time.Until(t), nil
	}
	return 0, fmt.Errorf("unparseable retry-after: %s", s)
}

// handleAnswerShortCommand toggles the answer_short directive via the
// /answer-short slash command. Returns an immediate text response without
// calling the LLM.
func (c *coordinator) handleAnswerShortCommand(ctx context.Context, prompt string) (*fantasy.AgentResult, error) {
	arg := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(prompt), "/answer-short"))
	arg = strings.ToLower(strings.TrimSpace(arg))

	current := c.currentAgent.AnswerShort()
	var enabled bool
	switch arg {
	case "on", "enable", "true", "1":
		enabled = true
	case "off", "disable", "false", "0":
		enabled = false
	default:
		enabled = !current
	}

	c.currentAgent.SetAnswerShort(enabled)
	if err := c.cfg.SetAnswerShort(config.ScopeWorkspace, enabled); err != nil {
		slog.Warn("Failed to persist answer_short setting", "error", err)
	}

	status := "OFF"
	if enabled {
		status = "ON"
	}
	msg := fmt.Sprintf("Answer short mode is now **%s** — prompts will be appended with the brief-answer directive.", status)
	if enabled {
		msg += "\n\nSetiap prompt akan ditambahkan: *Jawab singkat, jangan perlu banyak mikir*"
	} else {
		msg += "\n\nMode normal tanpa direktif jawab singkat."
	}
	return &fantasy.AgentResult{
		Response: fantasy.Response{
			Content: fantasy.ResponseContent{
				fantasy.TextContent{Text: msg},
			},
		},
	}, nil
}

func getProviderOptions(model Model, providerCfg config.ProviderConfig, sessionID string) fantasy.ProviderOptions {
	options := fantasy.ProviderOptions{}

	cfgOpts := []byte("{}")
	providerCfgOpts := []byte("{}")
	catwalkOpts := []byte("{}")

	if model.ModelCfg.ProviderOptions != nil {
		data, err := json.Marshal(model.ModelCfg.ProviderOptions)
		if err == nil {
			cfgOpts = data
		}
	}

	if providerCfg.ProviderOptions != nil {
		data, err := json.Marshal(providerCfg.ProviderOptions)
		if err == nil {
			providerCfgOpts = data
		}
	}

	if model.CatwalkCfg.Options.ProviderOptions != nil {
		data, err := json.Marshal(model.CatwalkCfg.Options.ProviderOptions)
		if err == nil {
			catwalkOpts = data
		}
	}

	readers := []io.Reader{
		bytes.NewReader(catwalkOpts),
		bytes.NewReader(providerCfgOpts),
		bytes.NewReader(cfgOpts),
	}

	got, err := jsons.Merge(readers)
	if err != nil {
		slog.Error("Could not merge call config", "err", err)
		return options
	}

	mergedOptions := make(map[string]any)

	err = json.Unmarshal([]byte(got), &mergedOptions)
	if err != nil {
		slog.Error("Could not create config for call", "err", err)
		return options
	}

	switch providerCfg.Type {
	case openai.Name, azure.Name:
		_, hasReasoningEffort := mergedOptions["reasoning_effort"]
		if !hasReasoningEffort && model.ModelCfg.ReasoningEffort != "" && model.CatwalkCfg.CanReason {
			mergedOptions["reasoning_effort"] = model.ModelCfg.ReasoningEffort
		}
		if openai.IsResponsesModel(model.CatwalkCfg.ID) {
			if openai.IsResponsesReasoningModel(model.CatwalkCfg.ID) {
				mergedOptions["reasoning_summary"] = "auto"
				mergedOptions["include"] = []openai.IncludeType{openai.IncludeReasoningEncryptedContent}
			}
			parsed, err := openai.ParseResponsesOptions(mergedOptions)
			if err == nil {
				options[openai.Name] = parsed
			}
		} else {
			parsed, err := openai.ParseOptions(mergedOptions)
			if err == nil {
				options[openai.Name] = parsed
			}
		}
	case anthropic.Name, bedrock.Name:
		var (
			_, hasEffort = mergedOptions["effort"]
			_, hasThink  = mergedOptions["thinking"]
		)
		switch {
		case !hasEffort && model.ModelCfg.ReasoningEffort != "" && model.CatwalkCfg.CanReason:
			mergedOptions["effort"] = model.ModelCfg.ReasoningEffort
		case !hasThink && model.ModelCfg.Think:
			mergedOptions["thinking"] = map[string]any{"budget_tokens": 2000}
		}
		parsed, err := anthropic.ParseOptions(mergedOptions)
		if err == nil {
			options[anthropic.Name] = parsed
		}

	case openrouter.Name:
		_, hasReasoning := mergedOptions["reasoning"]
		if !hasReasoning && model.ModelCfg.ReasoningEffort != "" {
			mergedOptions["reasoning"] = map[string]any{
				"enabled": true,
				"effort":  model.ModelCfg.ReasoningEffort,
			}
		}
		parsed, err := openrouter.ParseOptions(mergedOptions)
		if err == nil {
			options[openrouter.Name] = parsed
		}
	case vercel.Name:
		_, hasReasoning := mergedOptions["reasoning"]
		if !hasReasoning && model.ModelCfg.ReasoningEffort != "" {
			mergedOptions["reasoning"] = map[string]any{
				"enabled": true,
				"effort":  model.ModelCfg.ReasoningEffort,
			}
		}
		parsed, err := vercel.ParseOptions(mergedOptions)
		if err == nil {
			options[vercel.Name] = parsed
		}
	case google.Name:
		_, hasReasoning := mergedOptions["thinking_config"]
		if !hasReasoning {
			if strings.HasPrefix(model.CatwalkCfg.ID, "gemini-2") {
				mergedOptions["thinking_config"] = map[string]any{
					"thinking_budget":  2000,
					"include_thoughts": true,
				}
			} else {
				mergedOptions["thinking_config"] = map[string]any{
					"thinking_level":   model.ModelCfg.ReasoningEffort,
					"include_thoughts": true,
				}
			}
		}
		parsed, err := google.ParseOptions(mergedOptions)
		if err == nil {
			options[google.Name] = parsed
		}
	case openaicompat.Name, hyper.Name:
		extraBody := make(map[string]any)

		_, hasReasoningEffort := mergedOptions["reasoning_effort"]
		if !hasReasoningEffort && model.ModelCfg.ReasoningEffort != "" && model.CatwalkCfg.CanReason {
			switch providerCfg.ID {
			case string(catwalk.InferenceProviderIoNet):
				extraBody["reasoning"] = map[string]string{"effort": model.ModelCfg.ReasoningEffort}
			default:
				mergedOptions["reasoning_effort"] = model.ModelCfg.ReasoningEffort
			}
		}

		// "reasoning effort" is a standard OpenAI field, but "thinking" is not.
		// Setting it in the right way for each provider.
		// TODO: Abstract this in Fantasy somehow?
		// TODO: Allow custom providers to specify how to set this?
		switch providerCfg.ID {
		case hyper.Name:
			extraBody["thinking"] = model.ModelCfg.Think
		case string(catwalk.InferenceProviderIoNet):
			if _, ok := extraBody["reasoning"]; !ok && model.CatwalkCfg.CanReason {
				if model.ModelCfg.Think {
					extraBody["reasoning"] = map[string]string{"effort": "medium"}
				} else {
					extraBody["reasoning"] = map[string]string{"effort": "none"}
				}
			}
		case string(catwalk.InferenceProviderZAI), string(catwalk.InferenceProviderDeepSeek):
			if model.ModelCfg.Think || model.ModelCfg.ReasoningEffort != "" {
				extraBody["thinking"] = map[string]any{
					"type": "enabled",
				}
			} else {
				extraBody["thinking"] = map[string]any{
					"type": "disabled",
				}
			}
		}

		// Opencode gateway: group prompt cache per session, mirroring what
		// the opencode CLI itself sends (prompt_cache_key = session ID).
		if sessionID != "" && strings.HasPrefix(providerCfg.ID, "opencode") {
			extraBody["prompt_cache_key"] = sessionID
		}

		mergedOptions["extra_body"] = extraBody

		parsed, err := openaicompat.ParseOptions(mergedOptions)
		if err == nil {
			options[openaicompat.Name] = parsed
		}
	}

	return options
}

func mergeCallOptions(model Model, cfg config.ProviderConfig, sessionID string) (fantasy.ProviderOptions, *float64, *float64, *int64, *float64, *float64) {
	modelOptions := getProviderOptions(model, cfg, sessionID)
	temp := cmp.Or(model.ModelCfg.Temperature, model.CatwalkCfg.Options.Temperature)
	topP := cmp.Or(model.ModelCfg.TopP, model.CatwalkCfg.Options.TopP)
	topK := cmp.Or(model.ModelCfg.TopK, model.CatwalkCfg.Options.TopK)
	freqPenalty := cmp.Or(model.ModelCfg.FrequencyPenalty, model.CatwalkCfg.Options.FrequencyPenalty)
	presPenalty := cmp.Or(model.ModelCfg.PresencePenalty, model.CatwalkCfg.Options.PresencePenalty)
	return modelOptions, temp, topP, topK, freqPenalty, presPenalty
}

func (c *coordinator) buildAgent(ctx context.Context, prompt *promptpkg.Prompt, agent config.Agent, isSubAgent bool) (SessionAgent, error) {
	large, small, err := c.buildAgentModels(ctx, isSubAgent)
	if err != nil {
		return nil, err
	}

	largeProviderCfg, _ := c.cfg.Config().Providers.Get(large.ModelCfg.Provider)

	result := NewSessionAgent(SessionAgentOptions{
		LargeModel:          large,
		SmallModel:          small,
		SystemPromptPrefix:  largeProviderCfg.SystemPromptPrefix,
		SystemPrompt:        "",
		IsSubAgent:          isSubAgent,
		EnableAutoSummarize: c.cfg.Config().Options.EnableAutoSummarize,
		IsYolo:              c.permissions.SkipRequests(),
		Sessions:            c.sessions,
		Messages:            c.messages,
		Tools:               nil,
		Notify:              c.notify,
		RalphLoop:           c.cfg.Config().Options.RalphLoop,
		AnswerShort:         c.cfg.Config().Options.AnswerShort,
		AnswerShortPrompt:   c.cfg.Config().Options.AnswerShortPrompt,
	})

	c.readyWg.Go(func() error {
		systemPrompt, err := prompt.Build(ctx, large.ModelCfg.Provider, large.Model.Model(), c.cfg)
		if err != nil {
			return err
		}
		result.SetSystemPrompt(systemPrompt)
		return nil
	})

	c.readyWg.Go(func() error {
		tools, err := c.buildTools(ctx, agent, isSubAgent)
		if err != nil {
			return err
		}
		result.SetTools(tools)
		return nil
	})

	return result, nil
}

func (c *coordinator) buildTools(ctx context.Context, agent config.Agent, isSubAgent bool) ([]fantasy.AgentTool, error) {
	var allTools []fantasy.AgentTool
	if slices.Contains(agent.AllowedTools, AgentToolName) {
		agentTool, err := c.agentTool(ctx)
		if err != nil {
			return nil, err
		}
		allTools = append(allTools, agentTool)
	}

	if slices.Contains(agent.AllowedTools, tools.AgenticFetchToolName) {
		agenticFetchTool, err := c.agenticFetchTool(ctx, nil)
		if err != nil {
			return nil, err
		}
		allTools = append(allTools, agenticFetchTool)
	}

	// Get the model name for the agent
	modelID := ""
	if modelCfg, ok := c.cfg.Config().Models[agent.Model]; ok {
		if model := c.cfg.Config().GetModel(modelCfg.Provider, modelCfg.Model); model != nil {
			modelID = model.ID
		}
	}

	logFile := filepath.Join(c.cfg.Config().Options.DataDirectory, "logs", "skynet.log")

	// Build hook runners for PreToolUse and PostToolUse.
	var hookRunner *hooks.Runner
	if preToolHooks := c.cfg.Config().Hooks[hooks.EventPreToolUse]; len(preToolHooks) > 0 {
		hookRunner = hooks.NewRunner(preToolHooks, c.cfg.WorkingDir(), c.cfg.WorkingDir())
	}
	var postHookRunner *hooks.Runner
	if postToolHooks := c.cfg.Config().Hooks[hooks.EventPostToolUse]; len(postToolHooks) > 0 {
		postHookRunner = hooks.NewRunner(postToolHooks, c.cfg.WorkingDir(), c.cfg.WorkingDir())
	}

	// Initialize background agent manager once and reuse across builds.
	// This ensures spawned agents survive tool rebuilds (e.g. MCP updates).
	if backgroundAgentManager == nil {
		backgroundAgentManager = tools.NewBackgroundAgentManager(
			c.runBackgroundTask,
			tools.WithMaxConcurrentAgents(maxConcurrentAgents),
			tools.WithDefaultAgentTimeout(10*time.Minute),
			tools.WithOnComplete(func(agentID, sessionID, summary string) {
				// Enqueue a prompt to the main agent so it processes
				// the background task result on its next turn.
				c.currentAgent.EnqueuePrompt(sessionID,
					fmt.Sprintf("A background task has completed.\n\n"+
						"Agent: `%s`\nSummary: %s\n\n"+
						"Review the result and take appropriate action.",
						agentID, summary))
			}),
		)
	}

	// Initialize team orchestrator once and reuse across builds.
	if teamOrchestrator == nil {
		teamOrchestrator = tools.NewTeamOrchestrator(c.runBackgroundTask, maxConcurrentAgents)
	}

	allTools = append(allTools,
		tools.NewBashTool(c.permissions, c.cfg.WorkingDir(), c.cfg.Config().Options.Attribution, modelID),
		tools.NewCrushInfoTool(c.cfg, c.lspManager, c.allSkills, c.activeSkills, c.skillTracker),
		tools.NewCrushLogsTool(logFile),
		tools.NewJobOutputTool(),
		tools.NewJobKillTool(),
		tools.NewDownloadTool(c.permissions, c.cfg.WorkingDir(), nil),
		tools.NewEditTool(c.lspManager, c.permissions, c.history, c.filetracker, c.cfg.WorkingDir()),
		tools.NewHashlineEditTool(c.lspManager, c.permissions, c.history, c.filetracker, c.cfg.WorkingDir()),
		tools.NewMultiEditTool(c.lspManager, c.permissions, c.history, c.filetracker, c.cfg.WorkingDir()),
		tools.NewFetchTool(c.permissions, c.cfg.WorkingDir(), nil),
		tools.NewGlobTool(c.cfg.WorkingDir()),
		tools.NewGrepTool(c.cfg.WorkingDir(), c.cfg.Config().Tools.Grep),
		tools.NewLsTool(c.permissions, c.cfg.WorkingDir(), c.cfg.Config().Tools.Ls),
		tools.NewASTGrepSearchTool(c.cfg.WorkingDir()),
		tools.NewASTGrepReplaceTool(c.cfg.WorkingDir(), c.permissions),
		tools.NewPlannerTool(c.cfg.WorkingDir()),
		tools.NewSleepTool(),
		tools.NewTeamTool(c.cfg.WorkingDir(), teamOrchestrator),
		tools.NewSpawnAgentTool(c.cfg.WorkingDir(), backgroundAgentManager),
		tools.NewAgentStatusTool(),
		tools.NewCollectAgentTool(),
		tools.NewSourcegraphTool(nil),
		tools.NewTodosTool(c.sessions),
		tools.NewPersonaManageTool(c.cfg.WorkingDir()),
		tools.NewRoutineManageTool(c.cfg.WorkingDir()),
		tools.NewViewTool(c.lspManager, c.permissions, c.filetracker, c.skillTracker, c.cfg.WorkingDir(), c.cfg.Config().Options.SkillsPaths...),
		tools.NewWriteTool(c.lspManager, c.permissions, c.history, c.filetracker, c.cfg.WorkingDir()),
	)

	// Add LSP tools if user has configured LSPs or auto_lsp is enabled (nil or true).
	if len(c.cfg.Config().LSP) > 0 || c.cfg.Config().Options.AutoLSP == nil || *c.cfg.Config().Options.AutoLSP {
		allTools = append(allTools, tools.NewDiagnosticsTool(c.lspManager), tools.NewReferencesTool(c.lspManager), tools.NewLSPRestartTool(c.lspManager))
	}

	if len(c.cfg.Config().MCP) > 0 {
		allTools = append(
			allTools,
			tools.NewListMCPResourcesTool(c.cfg, c.permissions),
			tools.NewReadMCPResourceTool(c.cfg, c.permissions),
		)
	}

	var filteredTools []fantasy.AgentTool
	for _, tool := range allTools {
		if slices.Contains(agent.AllowedTools, tool.Info().Name) {
			filteredTools = append(filteredTools, tool)
		}
	}

	for _, tool := range tools.GetMCPTools(c.permissions, c.cfg, c.cfg.WorkingDir()) {
		if agent.AllowedMCP == nil {
			// No MCP restrictions
			filteredTools = append(filteredTools, tool)
			continue
		}
		if len(agent.AllowedMCP) == 0 {
			// No MCPs allowed
			slog.Debug("No MCPs allowed", "tool", tool.Name(), "agent", agent.Name)
			break
		}

		for mcp, tools := range agent.AllowedMCP {
			if mcp != tool.MCP() {
				continue
			}
			if len(tools) == 0 || slices.Contains(tools, tool.MCPToolName()) {
				filteredTools = append(filteredTools, tool)
				break
			}
			slog.Debug("MCP not allowed", "tool", tool.Name(), "agent", agent.Name)
		}
	}
	slices.SortFunc(filteredTools, func(a, b fantasy.AgentTool) int {
		return strings.Compare(a.Info().Name, b.Info().Name)
	})

	// Inject "required" into tool JSON Schema parameters so models know
	// which fields are mandatory. Works around charm.land/fantasy omitting
	// the top-level "required" array in schema.ToParameters().
	providerID := c.cfg.Config().Models[config.SelectedModelTypeLarge].Provider
	modelID = c.cfg.Config().Models[config.SelectedModelTypeLarge].Model
	filteredTools = patchToolSchemas(filteredTools, providerID, modelID)

	// Wrap tools with hook interception for the top-level agent only.
	// Sub-agents (the `agent` task tool, `agentic_fetch`, etc.) run
	// without hook interception to avoid firing the user's hook N times
	// per delegated turn. The top-level invocation of the sub-agent tool
	// itself is still wrapped from the coder's side.
	filteredTools = wrapToolsWithHooks(filteredTools, hookRunner, postHookRunner, isSubAgent)

	return filteredTools, nil
}

// TODO: when we support multiple agents we need to change this so that we pass in the agent specific model config
func (c *coordinator) buildAgentModels(ctx context.Context, isSubAgent bool) (Model, Model, error) {
	largeModelCfg, ok := c.cfg.Config().Models[config.SelectedModelTypeLarge]
	if !ok {
		return Model{}, Model{}, errLargeModelNotSelected
	}
	smallModelCfg, ok := c.cfg.Config().Models[config.SelectedModelTypeSmall]
	if !ok {
		return Model{}, Model{}, errSmallModelNotSelected
	}

	largeProviderCfg, ok := c.cfg.Config().Providers.Get(largeModelCfg.Provider)
	if !ok {
		return Model{}, Model{}, errLargeModelProviderNotConfigured
	}

	largeProvider, err := c.buildProvider(largeProviderCfg, largeModelCfg, isSubAgent)
	if err != nil {
		return Model{}, Model{}, err
	}

	smallProviderCfg, ok := c.cfg.Config().Providers.Get(smallModelCfg.Provider)
	if !ok {
		return Model{}, Model{}, errSmallModelProviderNotConfigured
	}

	smallProvider, err := c.buildProvider(smallProviderCfg, smallModelCfg, true)
	if err != nil {
		return Model{}, Model{}, err
	}

	var largeCatwalkModel *catwalk.Model
	var smallCatwalkModel *catwalk.Model

	for _, m := range largeProviderCfg.Models {
		if m.ID == largeModelCfg.Model {
			largeCatwalkModel = &m
		}
	}
	for _, m := range smallProviderCfg.Models {
		if m.ID == smallModelCfg.Model {
			smallCatwalkModel = &m
		}
	}

	if largeCatwalkModel == nil {
		return Model{}, Model{}, errLargeModelNotFound
	}

	if smallCatwalkModel == nil {
		return Model{}, Model{}, errSmallModelNotFound
	}

	largeModelID := largeModelCfg.Model
	smallModelID := smallModelCfg.Model

	if largeModelCfg.Provider == openrouter.Name && isExactoSupported(largeModelID) {
		largeModelID += ":exacto"
	}

	if smallModelCfg.Provider == openrouter.Name && isExactoSupported(smallModelID) {
		smallModelID += ":exacto"
	}

	largeModel, err := largeProvider.LanguageModel(ctx, largeModelID)
	if err != nil {
		return Model{}, Model{}, err
	}
	smallModel, err := smallProvider.LanguageModel(ctx, smallModelID)
	if err != nil {
		return Model{}, Model{}, err
	}

	return Model{
			Model:      largeModel,
			CatwalkCfg: *largeCatwalkModel,
			ModelCfg:   largeModelCfg,
			FlatRate:   largeProviderCfg.FlatRate,
		}, Model{
			Model:      smallModel,
			CatwalkCfg: *smallCatwalkModel,
			ModelCfg:   smallModelCfg,
			FlatRate:   smallProviderCfg.FlatRate,
		}, nil
}

func (c *coordinator) buildAnthropicProvider(baseURL, apiKey string, headers map[string]string, providerID string) (fantasy.Provider, error) {
	var opts []anthropic.Option

	switch {
	case strings.HasPrefix(apiKey, "Bearer "):
		// NOTE: Prevent the SDK from picking up the API key from env.
		os.Setenv("ANTHROPIC_API_KEY", "")
		headers["Authorization"] = apiKey
	case providerID == string(catwalk.InferenceProviderMiniMax) || providerID == string(catwalk.InferenceProviderMiniMaxChina):
		// NOTE: Prevent the SDK from picking up the API key from env.
		os.Setenv("ANTHROPIC_API_KEY", "")
		headers["Authorization"] = "Bearer " + apiKey
	case apiKey != "":
		// X-Api-Key header
		opts = append(opts, anthropic.WithAPIKey(apiKey))
	}

	if len(headers) > 0 {
		opts = append(opts, anthropic.WithHeaders(headers))
	}

	if baseURL != "" {
		opts = append(opts, anthropic.WithBaseURL(baseURL))
	}

	if c.cfg.Config().Options.Debug {
		httpClient := log.NewHTTPClient()
		opts = append(opts, anthropic.WithHTTPClient(httpClient))
	}
	return anthropic.New(opts...)
}

func (c *coordinator) buildOpenaiProvider(baseURL, apiKey string, headers map[string]string) (fantasy.Provider, error) {
	opts := []openai.Option{
		openai.WithAPIKey(apiKey),
		openai.WithUseResponsesAPI(),
		openai.WithResponsesAPIFunc(func(modelID string) bool {
			if openai.IsResponsesModel(modelID) {
				return true
			}
			id := strings.ToLower(modelID)
			return strings.Contains(id, "gpt-5") || strings.Contains(id, "gpt-5.")
		}),
	}
	if c.cfg.Config().Options.Debug {
		httpClient := log.NewHTTPClient()
		opts = append(opts, openai.WithHTTPClient(httpClient))
	}
	if len(headers) > 0 {
		opts = append(opts, openai.WithHeaders(headers))
	}
	if baseURL != "" {
		opts = append(opts, openai.WithBaseURL(baseURL))
	}
	return openai.New(opts...)
}

func (c *coordinator) buildOpenrouterProvider(_, apiKey string, headers map[string]string) (fantasy.Provider, error) {
	opts := []openrouter.Option{
		openrouter.WithAPIKey(apiKey),
	}
	if c.cfg.Config().Options.Debug {
		httpClient := log.NewHTTPClient()
		opts = append(opts, openrouter.WithHTTPClient(httpClient))
	}
	if len(headers) > 0 {
		opts = append(opts, openrouter.WithHeaders(headers))
	}
	return openrouter.New(opts...)
}

func (c *coordinator) buildVercelProvider(_, apiKey string, headers map[string]string) (fantasy.Provider, error) {
	opts := []vercel.Option{
		vercel.WithAPIKey(apiKey),
	}
	if c.cfg.Config().Options.Debug {
		httpClient := log.NewHTTPClient()
		opts = append(opts, vercel.WithHTTPClient(httpClient))
	}
	if len(headers) > 0 {
		opts = append(opts, vercel.WithHeaders(headers))
	}
	return vercel.New(opts...)
}

func (c *coordinator) buildOpenaiCompatProvider(baseURL, apiKey string, headers map[string]string, extraBody map[string]any, providerID string, isSubAgent bool) (fantasy.Provider, error) {
	opts := []openaicompat.Option{
		openaicompat.WithBaseURL(baseURL),
		openaicompat.WithAPIKey(apiKey),
	}

	// Set HTTP client based on provider and debug mode.
	var httpClient *http.Client
	isCommandCode := strings.Contains(baseURL, "commandcode.ai") || providerID == "commandcode"
	_ = os.WriteFile("/tmp/cc_build.log", []byte(fmt.Sprintf("buildOpenaiCompat providerID=%s baseURL=%s isCC=%v\n", providerID, baseURL, isCommandCode)), 0644)
	if isCommandCode {
		base := http.DefaultTransport
		if c.cfg.Config().Options.Debug {
			if dbg := log.NewHTTPClient(); dbg.Transport != nil {
				base = dbg.Transport
			}
		}
		httpClient = &http.Client{Transport: &commandcode.Transport{Base: base, WorkingDir: c.cfg.WorkingDir()}}
	} else if providerID == string(catwalk.InferenceProviderCopilot) {
		opts = append(opts,
			openaicompat.WithUseResponsesAPI(),
			openaicompat.WithResponsesAPIFunc(func(modelID string) bool {
				return copilotResponsesModels[modelID]
			}),
		)
		httpClient = copilot.NewClient(isSubAgent, c.cfg.Config().Options.Debug)
	} else if strings.HasPrefix(providerID, "opencode") {
		// Opencode gateway serves some model families (e.g. muse) only via
		// the Responses API; chat completions returns 500 for them while
		// /responses works. Route per-model like the opencode CLI does.
		opts = append(opts,
			openaicompat.WithUseResponsesAPI(),
			openaicompat.WithResponsesAPIFunc(opencodeNeedsResponsesAPI),
		)
		// Fantasy applies per-call ExtraBody only on the chat completions
		// path, so the prompt_cache_key set in getProviderOptions never
		// reaches /responses. Inject it at the transport level instead,
		// reusing the same stable session id the gateway routes on.
		base := http.DefaultTransport
		if c.cfg.Config().Options.Debug {
			if dbg := log.NewHTTPClient(); dbg.Transport != nil {
				base = dbg.Transport
			}
		}
		httpClient = &http.Client{
			Transport: newOpencodeCacheTransport(
				base,
				stableOpenCodeSessionID(c.cfg.Config().Options.DataDirectory),
			),
		}
	} else if providerID == "MuseV1Responses" {
		// Direct api.meta.ai provider: vision (input_image) and tool calls
		// only work via /v1/responses. Route every model there.
		opts = append(opts,
			openaicompat.WithUseResponsesAPI(),
			openaicompat.WithResponsesAPIFunc(museV1ResponsesAlways),
		)
	} else if c.cfg.Config().Options.Debug {
		httpClient = log.NewHTTPClient()
	}
	if httpClient != nil {
		opts = append(opts, openaicompat.WithHTTPClient(httpClient))
	}

	if len(headers) > 0 {
		opts = append(opts, openaicompat.WithHeaders(headers))
	}

	for extraKey, extraValue := range extraBody {
		opts = append(opts, openaicompat.WithSDKOptions(openaisdk.WithJSONSet(extraKey, extraValue)))
	}

	return openaicompat.New(opts...)
}

// opencodeNeedsResponsesAPI reports whether the opencode gateway serves the
// given model only via the Responses API. Per the official endpoint table:
// muse family, grok-4.6, and gpt-5.6-luna live on /responses; everything
// else is chat completions (or /messages, which also answers chat here).
func opencodeNeedsResponsesAPI(modelID string) bool {
	id := strings.ToLower(modelID)
	switch {
	case strings.Contains(id, "muse"):
		return true
	case strings.HasPrefix(id, "grok-4."), strings.HasPrefix(id, "gpt-5.6"):
		return true
	}
	return false
}

// museV1ResponsesAlways reports whether the model must use the Responses API.
// The MuseV1Responses provider talks directly to api.meta.ai, where vision
// (input_image) and tool calls only work via /v1/responses; the chat
// completions endpoint ignores images (content: null) and rejects malformed
// arguments. So every model on this provider is responses-only.
func museV1ResponsesAlways(_ string) bool {
	return true
}

// opencodeCacheTransport injects prompt_cache_key into /responses request
// bodies bound for the opencode gateway.
//
// The official opencode CLI sends prompt_cache_key on every Responses API
// call; upstream groups and reuses its prefix cache by that value. Skynet
// sets the field via per-call ExtraBody, but fantasy only applies ExtraBody
// on the chat completions path, so it silently disappears for models routed
// to /responses (muse, grok-4.6, gpt-5.6). Injecting at the transport level
// keeps the fix inside Skynet.
type opencodeCacheTransport struct {
	base      http.RoundTripper
	sessionID string
}

// newOpencodeCacheTransport wraps base so that Responses API requests carry
// prompt_cache_key. It returns base unchanged when there is no session id to
// send, so nothing is ever injected with an empty value.
func newOpencodeCacheTransport(base http.RoundTripper, sessionID string) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	if sessionID == "" {
		return base
	}
	return &opencodeCacheTransport{base: base, sessionID: sessionID}
}

func (t *opencodeCacheTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body == nil || !strings.HasSuffix(req.URL.Path, "/responses") {
		return t.base.RoundTrip(req)
	}

	body, err := io.ReadAll(req.Body)
	_ = req.Body.Close()
	if err != nil {
		return nil, err
	}

	patched, err := withPromptCacheKey(body, t.sessionID)
	if err != nil {
		// Malformed or already-keyed body: forward it untouched rather than
		// failing a request that might otherwise succeed.
		patched = body
	}

	req.Body = io.NopCloser(bytes.NewReader(patched))
	req.ContentLength = int64(len(patched))
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(patched)), nil
	}
	return t.base.RoundTrip(req)
}

// withPromptCacheKey inserts prompt_cache_key at the head of a JSON object
// without re-encoding it.
//
// Re-marshalling would reorder every field; a textual splice keeps the rest
// of the payload byte-identical across turns, which is what upstream's prefix
// cache actually keys on.
func withPromptCacheKey(body []byte, key string) ([]byte, error) {
	trimmed := bytes.TrimLeft(body, " \t\r\n")
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, errors.New("opencode cache: body is not a JSON object")
	}
	if bytes.Contains(trimmed, []byte(`"prompt_cache_key"`)) {
		return body, nil
	}

	encodedKey, err := json.Marshal(key)
	if err != nil {
		return nil, fmt.Errorf("opencode cache: marshal key: %w", err)
	}

	field := make([]byte, 0, len(encodedKey)+21)
	field = append(field, `"prompt_cache_key":`...)
	field = append(field, encodedKey...)
	field = append(field, ',')

	out := make([]byte, 0, len(body)+len(field))
	out = append(out, body[:len(body)-len(trimmed)]...)
	out = append(out, '{')
	out = append(out, field...)
	out = append(out, trimmed[1:]...)
	return out, nil
}

func (c *coordinator) buildAzureProvider(baseURL, apiKey string, headers map[string]string, options map[string]string) (fantasy.Provider, error) {
	opts := []azure.Option{
		azure.WithBaseURL(baseURL),
		azure.WithAPIKey(apiKey),
		azure.WithUseResponsesAPI(),
	}
	if c.cfg.Config().Options.Debug {
		httpClient := log.NewHTTPClient()
		opts = append(opts, azure.WithHTTPClient(httpClient))
	}
	if options == nil {
		options = make(map[string]string)
	}
	if apiVersion, ok := options["apiVersion"]; ok {
		opts = append(opts, azure.WithAPIVersion(apiVersion))
	}
	if len(headers) > 0 {
		opts = append(opts, azure.WithHeaders(headers))
	}

	return azure.New(opts...)
}

func (c *coordinator) buildBedrockProvider(apiKey string, headers map[string]string) (fantasy.Provider, error) {
	var opts []bedrock.Option
	if c.cfg.Config().Options.Debug {
		httpClient := log.NewHTTPClient()
		opts = append(opts, bedrock.WithHTTPClient(httpClient))
	}
	if len(headers) > 0 {
		opts = append(opts, bedrock.WithHeaders(headers))
	}
	switch {
	case apiKey != "":
		opts = append(opts, bedrock.WithAPIKey(apiKey))
	case os.Getenv("AWS_BEARER_TOKEN_BEDROCK") != "":
		opts = append(opts, bedrock.WithAPIKey(os.Getenv("AWS_BEARER_TOKEN_BEDROCK")))
	default:
		// Skip, let the SDK do authentication.
	}
	return bedrock.New(opts...)
}

func (c *coordinator) buildGoogleProvider(baseURL, apiKey string, headers map[string]string) (fantasy.Provider, error) {
	opts := []google.Option{
		google.WithBaseURL(baseURL),
		google.WithGeminiAPIKey(apiKey),
	}
	if c.cfg.Config().Options.Debug {
		httpClient := log.NewHTTPClient()
		opts = append(opts, google.WithHTTPClient(httpClient))
	}
	if len(headers) > 0 {
		opts = append(opts, google.WithHeaders(headers))
	}
	return google.New(opts...)
}

func (c *coordinator) buildGoogleVertexProvider(headers map[string]string, options map[string]string) (fantasy.Provider, error) {
	opts := []google.Option{}
	if c.cfg.Config().Options.Debug {
		httpClient := log.NewHTTPClient()
		opts = append(opts, google.WithHTTPClient(httpClient))
	}
	if len(headers) > 0 {
		opts = append(opts, google.WithHeaders(headers))
	}

	project := options["project"]
	location := options["location"]

	opts = append(opts, google.WithVertex(project, location))

	return google.New(opts...)
}

func (c *coordinator) isAnthropicThinking(model config.SelectedModel) bool {
	if model.Think {
		return true
	}
	opts, err := anthropic.ParseOptions(model.ProviderOptions)
	return err == nil && opts.Thinking != nil
}

// openCodeSessionID returns a session identifier for opencode.ai providers.
// It mirrors the opencode CLI generator exactly: "ses_" + 6-byte big-endian
// (millisecond timestamp * 0x1000 + counter) hex + 14 base62 characters.
// Requests to opencode.ai are routed to the upstream serving the selected
// model based on this session id; without it some models (e.g.
// deepseek-v4-flash on opencode-go) are reported as unavailable.
var (
	sessionIDMu      sync.Mutex
	lastSessionTime  int64
	sessionIDCounter uint64
)

func openCodeSessionID() string {
	sessionIDMu.Lock()
	defer sessionIDMu.Unlock()
	now := time.Now().UnixMilli()
	if now != lastSessionTime {
		lastSessionTime = now
		sessionIDCounter = 0
	}
	sessionIDCounter++
	v := now*0x1000 + int64(sessionIDCounter)
	timeBytes := make([]byte, 6)
	for i := 0; i < 6; i++ {
		timeBytes[i] = byte(v >> (40 - 8*i))
	}
	return "ses_" + hex.EncodeToString(timeBytes) + randomBase62(14)
}

func randomBase62(length int) string {
	const chars = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	b := make([]byte, length)
	for i := range b {
		b[i] = chars[rand.IntN(len(chars))]
	}
	return string(b)
}

// isOpencodeProvider reports whether the provider talks to the opencode.ai
// gateway. The gateway is served under several aliases (opencode-go,
// opencode-zen and user-defined variants such as "opencode-zen-<name>"), so
// match on the id prefix and the base URL instead of an exact id.
func isOpencodeProvider(providerCfg config.ProviderConfig) bool {
	if strings.HasPrefix(providerCfg.ID, "opencode") {
		return true
	}
	return strings.Contains(providerCfg.BaseURL, "opencode.ai")
}

// opencodeSessionIDFile is where the persistent gateway session id lives,
// relative to the Skynet data directory.
const opencodeSessionIDFile = "opencode_session_id"

// stableOpenCodeSessionID returns the gateway session id for dataDir, cached
// for the lifetime of the process and persisted across processes.
//
// Stability is what matters, not uniqueness: x-opencode-session pins the
// request to an upstream worker whose prefix cache is per-worker. A random id
// per process (the previous behaviour) sent every `skynet run` to an
// arbitrary worker, which measured as 0% cache hits for models whose upstream
// does not share a global prefix cache (e.g. deepseek-v4.1-flash),
// versus ~94% once the id is stable.
func stableOpenCodeSessionID(dataDir string) string {
	opencodeSessionIDsMu.Lock()
	defer opencodeSessionIDsMu.Unlock()
	if id, ok := opencodeSessionIDs[dataDir]; ok {
		return id
	}
	id := loadOrCreateOpencodeSessionID(dataDir)
	opencodeSessionIDs[dataDir] = id
	return id
}

var (
	opencodeSessionIDsMu sync.Mutex
	opencodeSessionIDs   = make(map[string]string)
)

// loadOrCreateOpencodeSessionID reads the persisted session id, creating one
// on first use. With no data directory it falls back to a random id.
func loadOrCreateOpencodeSessionID(dataDir string) string {
	if dataDir == "" {
		return openCodeSessionID()
	}
	path := filepath.Join(dataDir, opencodeSessionIDFile)
	if id := readOpencodeSessionID(path); id != "" {
		return id
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return openCodeSessionID()
	}
	// O_EXCL so concurrent first runs converge on one id: the loser reads the
	// winner's value instead of overwriting it.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if id := readOpencodeSessionID(path); id != "" {
			return id
		}
		// The file exists but is unusable: replace it, otherwise every process
		// would keep generating a different id and the cache would never warm.
		id := openCodeSessionID()
		if writeErr := os.WriteFile(path, []byte(id), 0o600); writeErr != nil {
			return id
		}
		return id
	}
	id := openCodeSessionID()
	_, writeErr := f.WriteString(id)
	if closeErr := f.Close(); writeErr != nil || closeErr != nil {
		return id
	}
	return id
}

func readOpencodeSessionID(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	id := strings.TrimSpace(string(b))
	if !isOpencodeSessionID(id) {
		return ""
	}
	return id
}

// isOpencodeSessionID validates the opencode CLI session id shape ("ses_"
// followed by 26 base62 characters) so a corrupt file cannot poison the
// routing header.
func isOpencodeSessionID(id string) bool {
	const prefix = "ses_"
	if !strings.HasPrefix(id, prefix) || len(id) != len(prefix)+26 {
		return false
	}
	for _, r := range id[len(prefix):] {
		switch {
		case r >= '0' && r <= '9', r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z':
		default:
			return false
		}
	}
	return true
}

// providerHeaders returns the HTTP headers to send with requests to the
// given provider, merging user-configured extra headers with provider
// specific defaults.
func providerHeaders(providerCfg config.ProviderConfig, anthropicThinking bool, dataDir string) map[string]string {
	headers := maps.Clone(providerCfg.ExtraHeaders)
	if headers == nil {
		headers = make(map[string]string)
	}

	// handle special headers for anthropic
	if providerCfg.Type == anthropic.Name && anthropicThinking {
		if v, ok := headers["anthropic-beta"]; ok {
			headers["anthropic-beta"] = v + ",interleaved-thinking-2025-05-14"
		} else {
			headers["anthropic-beta"] = "interleaved-thinking-2025-05-14"
		}
	}

	// opencode.ai routes requests to the upstream serving the selected model
	// based on x-opencode-session, and that upstream's prefix cache only hits
	// when the value stays constant. Always send the persistent id.
	if isOpencodeProvider(providerCfg) {
		headers["x-opencode-session"] = stableOpenCodeSessionID(dataDir)
		// Identify as the opencode CLI so the gateway accepts free-tier use.
		headers["x-opencode-client"] = "cli"
		headers["User-Agent"] = "opencode/" + version.Version
	}

	return headers
}

func (c *coordinator) buildProvider(providerCfg config.ProviderConfig, model config.SelectedModel, isSubAgent bool) (fantasy.Provider, error) {
	headers := providerHeaders(providerCfg, c.isAnthropicThinking(model), c.cfg.Config().Options.DataDirectory)

	apiKey, _ := c.cfg.Resolve(providerCfg.APIKey)
	baseURL, _ := c.cfg.Resolve(providerCfg.BaseURL)

	switch providerCfg.Type {
	case openai.Name:
		return c.buildOpenaiProvider(baseURL, apiKey, headers)
	case anthropic.Name:
		return c.buildAnthropicProvider(baseURL, apiKey, headers, providerCfg.ID)
	case openrouter.Name:
		return c.buildOpenrouterProvider(baseURL, apiKey, headers)
	case vercel.Name:
		return c.buildVercelProvider(baseURL, apiKey, headers)
	case azure.Name:
		return c.buildAzureProvider(baseURL, apiKey, headers, providerCfg.ExtraParams)
	case bedrock.Name:
		return c.buildBedrockProvider(apiKey, headers)
	case google.Name:
		return c.buildGoogleProvider(baseURL, apiKey, headers)
	case "google-vertex":
		return c.buildGoogleVertexProvider(headers, providerCfg.ExtraParams)
	case openaicompat.Name, hyper.Name:
		switch providerCfg.ID {
		case hyper.Name:
			baseURL = hyper.BaseURL() + "/v1"
			headers["x-skynet-id"] = event.GetID()
		case string(catwalk.InferenceProviderZAI):
			if providerCfg.ExtraBody == nil {
				providerCfg.ExtraBody = map[string]any{}
			}
			providerCfg.ExtraBody["tool_stream"] = true
		}
		p, err := c.buildOpenaiCompatProvider(baseURL, apiKey, headers, providerCfg.ExtraBody, providerCfg.ID, isSubAgent)
		if err != nil {
			return nil, err
		}
		if strings.HasPrefix(providerCfg.ID, "b-ai") || strings.Contains(providerCfg.ID, "deepseek") {
			p = newDeepseekProvider(p)
		}
		return p, nil
	default:
		return nil, fmt.Errorf("provider type not supported: %q", providerCfg.Type)
	}
}

func isExactoSupported(modelID string) bool {
	supportedModels := []string{
		"moonshotai/kimi-k2-0905",
		"deepseek/deepseek-v3.1-terminus",
		"z-ai/glm-4.6",
		"openai/gpt-oss-120b",
		"qwen/qwen3-coder",
	}
	return slices.Contains(supportedModels, modelID)
}

// SetAutoCompactTokens sets the auto-compact threshold for a session on
// the main agent. A positive value compacts at an exact token count;
// zero disables custom compaction for the session.
func (c *coordinator) SetAutoCompactTokens(sessionID string, tokens int64) {
	c.currentAgent.SetAutoCompactTokens(sessionID, tokens)
}

// AutoCompactTokens returns the custom auto-compact threshold for a
// session, or zero when disabled (default behavior).
func (c *coordinator) AutoCompactTokens(sessionID string) int64 {
	return c.currentAgent.AutoCompactTokens(sessionID)
}

func (c *coordinator) Cancel(sessionID string) {
	c.currentAgent.Cancel(sessionID)
}

func (c *coordinator) CancelAll() {
	c.currentAgent.CancelAll()
}

// SetAutonomous toggles Autonomous Mode. Enabling it ensures the per-folder
// persona, rules and routines files exist and auto-approves permissions for
// the session.
func (c *coordinator) SetAutonomous(sessionID string, enabled bool) error {
	if enabled {
		if _, err := persona.EnsureAutonomousFiles(c.cfg.WorkingDir()); err != nil {
			return fmt.Errorf("autonomous: %w", err)
		}
		if sessionID != "" && c.permissions != nil {
			c.permissions.AutoApproveSession(sessionID)
		}
	}
	c.autonomousMu.Lock()
	c.autonomousEnabled = enabled
	if sessionID != "" {
		c.autonomousSessionID = sessionID
	}
	c.autonomousMu.Unlock()
	if c.currentAgent != nil {
		c.currentAgent.SetAutonomousMode(enabled)
	}
	slog.Info("Autonomous mode changed", "enabled", enabled, "session_id", sessionID)
	return nil
}

// AutonomousMode reports whether Autonomous Mode is currently on.
func (c *coordinator) AutonomousMode() bool {
	c.autonomousMu.RLock()
	defer c.autonomousMu.RUnlock()
	return c.autonomousEnabled
}

// AutonomousSessionID returns the session bound to Autonomous Mode.
func (c *coordinator) AutonomousSessionID() string {
	c.autonomousMu.RLock()
	defer c.autonomousMu.RUnlock()
	return c.autonomousSessionID
}

// SetAutonomousExtraRules sets extra rules appended to the autonomous prompt
// for this process (e.g. passed with --rules).
func (c *coordinator) SetAutonomousExtraRules(rules string) {
	c.autonomousMu.Lock()
	c.autonomousExtraRules = rules
	c.autonomousMu.Unlock()
}

func (c *coordinator) autonomousExtraRulesValue() string {
	c.autonomousMu.RLock()
	defer c.autonomousMu.RUnlock()
	return c.autonomousExtraRules
}

// buildSystemPrompt builds the base coder prompt and appends the autonomous
// persona/rules block when Autonomous Mode is on. With the mode off the
// output is identical to the plain coder prompt.
func (c *coordinator) buildSystemPrompt(ctx context.Context, provider, model string) (string, error) {
	p, err := coderPrompt(promptpkg.WithWorkingDir(c.cfg.WorkingDir()))
	if err != nil {
		return "", err
	}
	systemPrompt, err := p.Build(ctx, provider, model, c.cfg)
	if err != nil {
		return "", err
	}
	if !c.AutonomousMode() {
		return systemPrompt, nil
	}
	block, err := persona.BuildAutonomousPromptBlock(c.cfg.WorkingDir(), c.autonomousExtraRulesValue())
	if err != nil {
		return "", err
	}
	return strings.TrimRight(systemPrompt, "\n") + "\n\n" + block, nil
}

func (c *coordinator) ClearQueue(sessionID string) {
	c.currentAgent.ClearQueue(sessionID)
}

func (c *coordinator) IsBusy() bool {
	return c.currentAgent.IsBusy()
}

func (c *coordinator) IsSessionBusy(sessionID string) bool {
	return c.currentAgent.IsSessionBusy(sessionID)
}

func (c *coordinator) Model() Model {
	return c.currentAgent.Model()
}

func (c *coordinator) UpdateModels(ctx context.Context) error {
	// build the models again so we make sure we get the latest config
	large, small, err := c.buildAgentModels(ctx, false)
	if err != nil {
		return err
	}
	c.currentAgent.SetModels(large, small)

	agentCfg, ok := c.cfg.Config().Agents[config.AgentCoder]
	if !ok {
		return errCoderAgentNotConfigured
	}

	tools, err := c.buildTools(ctx, agentCfg, false)
	if err != nil {
		return err
	}
	c.currentAgent.SetTools(tools)
	return nil
}

func (c *coordinator) QueuedPrompts(sessionID string) int {
	return c.currentAgent.QueuedPrompts(sessionID)
}

func (c *coordinator) QueuedPromptsList(sessionID string) []string {
	return c.currentAgent.QueuedPromptsList(sessionID)
}

func (c *coordinator) Summarize(ctx context.Context, sessionID string) error {
	providerCfg, ok := c.cfg.Config().Providers.Get(c.currentAgent.Model().ModelCfg.Provider)
	if !ok {
		return errModelProviderNotConfigured
	}

	if err := c.refreshTokenIfExpired(ctx, providerCfg); err != nil {
		slog.Error("Failed to refresh OAuth2 token before summarize. Proceeding with existing token.", "error", err)
	}

	summarize := func() error {
		return c.currentAgent.Summarize(ctx, sessionID, getProviderOptions(c.currentAgent.Model(), providerCfg, sessionID))
	}

	err := summarize()
	if err != nil && c.isUnauthorized(err) {
		if retryErr := c.retryAfterUnauthorized(ctx, providerCfg); retryErr == nil {
			return summarize()
		}
	}

	return err
}

// refreshTokenIfExpired proactively refreshes the OAuth token if it has expired.
func (c *coordinator) refreshTokenIfExpired(ctx context.Context, providerCfg config.ProviderConfig) error {
	if providerCfg.OAuthToken == nil || !providerCfg.OAuthToken.IsExpired() {
		return nil
	}
	slog.Debug("Token needs to be refreshed", "provider", providerCfg.ID)
	return c.refreshOAuth2Token(ctx, providerCfg)
}

// retryAfterUnauthorized attempts to refresh credentials after receiving a 401
// and returns nil if retry should be attempted.
func (c *coordinator) retryAfterUnauthorized(ctx context.Context, providerCfg config.ProviderConfig) error {
	switch {
	case providerCfg.OAuthToken != nil:
		slog.Debug("Received 401. Refreshing token and retrying", "provider", providerCfg.ID)
		return c.refreshOAuth2Token(ctx, providerCfg)
	case strings.Contains(providerCfg.APIKeyTemplate, "$"):
		slog.Debug("Received 401. Refreshing API Key template and retrying", "provider", providerCfg.ID)
		return c.refreshApiKeyTemplate(ctx, providerCfg)
	default:
		return nil
	}
}

func (c *coordinator) isUnauthorized(err error) bool {
	var providerErr *fantasy.ProviderError
	return errors.As(err, &providerErr) && providerErr.StatusCode == http.StatusUnauthorized
}

func (c *coordinator) refreshOAuth2Token(ctx context.Context, providerCfg config.ProviderConfig) error {
	if err := c.cfg.RefreshOAuthToken(ctx, config.ScopeGlobal, providerCfg.ID); err != nil {
		slog.Error("Failed to refresh OAuth token after 401 error", "provider", providerCfg.ID, "error", err)
		return err
	}
	if err := c.UpdateModels(ctx); err != nil {
		return err
	}
	return nil
}

func (c *coordinator) refreshApiKeyTemplate(ctx context.Context, providerCfg config.ProviderConfig) error {
	newAPIKey, err := c.cfg.Resolve(providerCfg.APIKeyTemplate)
	if err != nil {
		slog.Error("Failed to re-resolve API key after 401 error", "provider", providerCfg.ID, "error", err)
		return err
	}

	providerCfg.APIKey = newAPIKey
	c.cfg.Config().Providers.Set(providerCfg.ID, providerCfg)

	if err := c.UpdateModels(ctx); err != nil {
		return err
	}
	return nil
}

// subAgentParams holds the parameters for running a sub-agent.
type subAgentParams struct {
	Agent          SessionAgent
	SessionID      string
	AgentMessageID string
	ToolCallID     string
	Prompt         string
	SessionTitle   string
	// SessionSetup is an optional callback invoked after session creation
	// but before agent execution, for custom session configuration.
	SessionSetup func(sessionID string)
}

// runSubAgent runs a sub-agent and handles session management and cost accumulation.
// It creates a sub-session, runs the agent with the given prompt, and propagates
// the cost to the parent session.
func (c *coordinator) runSubAgent(ctx context.Context, params subAgentParams) (fantasy.ToolResponse, error) {
	// Create sub-session
	agentToolSessionID := c.sessions.CreateAgentToolSessionID(params.AgentMessageID, params.ToolCallID)
	session, err := c.sessions.CreateTaskSession(ctx, agentToolSessionID, params.SessionID, params.SessionTitle)
	if err != nil {
		return fantasy.ToolResponse{}, fmt.Errorf("create session: %w", err)
	}

	// Call session setup function if provided
	if params.SessionSetup != nil {
		params.SessionSetup(session.ID)
	}

	// Get model configuration
	model := params.Agent.Model()
	maxTokens := model.CatwalkCfg.DefaultMaxTokens
	if model.ModelCfg.MaxTokens != 0 {
		maxTokens = model.ModelCfg.MaxTokens
	}

	providerCfg, ok := c.cfg.Config().Providers.Get(model.ModelCfg.Provider)
	if !ok {
		return fantasy.ToolResponse{}, errModelProviderNotConfigured
	}

	// Run the agent
	result, err := params.Agent.Run(ctx, SessionAgentCall{
		SessionID:        session.ID,
		Prompt:           params.Prompt,
		MaxOutputTokens:  maxTokens,
		ProviderOptions:  getProviderOptions(model, providerCfg, session.ID),
		Temperature:      model.ModelCfg.Temperature,
		TopP:             model.ModelCfg.TopP,
		TopK:             model.ModelCfg.TopK,
		FrequencyPenalty: model.ModelCfg.FrequencyPenalty,
		PresencePenalty:  model.ModelCfg.PresencePenalty,
		NonInteractive:   true,
	})
	if err != nil {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("Failed to generate response: %s", err)), nil
	}

	// Update parent session cost
	if err := c.updateParentSessionCost(ctx, session.ID, params.SessionID); err != nil {
		return fantasy.ToolResponse{}, err
	}

	return fantasy.NewTextResponse(result.Response.Content.Text()), nil
}

// runBackgroundTask runs an agent task in isolation, without a parent session.
// Used by the BackgroundAgentManager for async background agent execution.
// It creates a standalone session, builds a task agent, executes the prompt,
// and returns the text result. The caller is responsible for timeout/cancellation
// via the supplied context.
func (c *coordinator) runBackgroundTask(ctx context.Context, userPrompt string) (string, error) {
	return c.runBackgroundTaskWithAgent(ctx, config.AgentTask, userPrompt)
}

// runBackgroundTaskWithAgent is runBackgroundTask with a selectable agent.
// Workers in swarm mode need the coder agent because the task agent is
// read-only by design.
func (c *coordinator) runBackgroundTaskWithAgent(ctx context.Context, agentID string, userPrompt string) (string, error) {
	agentCfg, ok := c.cfg.Config().Agents[agentID]
	if !ok {
		return "", fmt.Errorf("%s agent not configured", agentID)
	}

	p, err := taskPrompt(promptpkg.WithWorkingDir(c.cfg.WorkingDir()))
	if err != nil {
		return "", err
	}

	agent, err := c.buildAgent(ctx, p, agentCfg, true)
	if err != nil {
		return "", err
	}

	// Create a standalone session for this background task.
	sess, err := c.sessions.Create(ctx, "Background Task")
	if err != nil {
		return "", fmt.Errorf("create session: %w", err)
	}

	// Auto-approve permissions for background tasks.
	c.permissions.AutoApproveSession(sess.ID)

	model := agent.Model()
	maxTokens := model.CatwalkCfg.DefaultMaxTokens
	if model.ModelCfg.MaxTokens != 0 {
		maxTokens = model.ModelCfg.MaxTokens
	}

	providerCfg, ok := c.cfg.Config().Providers.Get(model.ModelCfg.Provider)
	if !ok {
		return "", errors.New("model provider not configured")
	}

	result, err := agent.Run(ctx, SessionAgentCall{
		SessionID:        sess.ID,
		Prompt:           userPrompt,
		MaxOutputTokens:  maxTokens,
		ProviderOptions:  getProviderOptions(model, providerCfg, sess.ID),
		Temperature:      model.ModelCfg.Temperature,
		TopP:             model.ModelCfg.TopP,
		TopK:             model.ModelCfg.TopK,
		FrequencyPenalty: model.ModelCfg.FrequencyPenalty,
		PresencePenalty:  model.ModelCfg.PresencePenalty,
		NonInteractive:   true,
	})
	if err != nil {
		return "", err
	}

	return result.Response.Content.Text(), nil
}

// backgroundAgentManager is the shared background agent manager used by all tools.
// It is initialized once in buildTools and reused across spawn calls.
var backgroundAgentManager *tools.BackgroundAgentManager

// teamOrchestrator is the shared team orchestrator used by the team tool.
// It is initialized once in buildTools and reused across rebuilds.
var teamOrchestrator *tools.TeamOrchestrator

// maxConcurrentAgents controls how many background/team tasks can run simultaneously.
const maxConcurrentAgents = 5

// updateParentSessionCost accumulates the cost from a child session to its parent session.
func (c *coordinator) updateParentSessionCost(ctx context.Context, childSessionID, parentSessionID string) error {
	childSession, err := c.sessions.Get(ctx, childSessionID)
	if err != nil {
		return fmt.Errorf("get child session: %w", err)
	}

	parentSession, err := c.sessions.Get(ctx, parentSessionID)
	if err != nil {
		return fmt.Errorf("get parent session: %w", err)
	}

	parentSession.Cost += childSession.Cost

	if _, err := c.sessions.Save(ctx, parentSession); err != nil {
		return fmt.Errorf("save parent session: %w", err)
	}

	return nil
}

// discoverSkills runs the skill discovery pipeline and returns both the
// pre-filter (all discovered, after dedup) and post-filter (active) lists.
// It also emits a single diagnostic log line summarising the outcome to
// help track skill-loading health over time.
func discoverSkills(cfg *config.ConfigStore) (allSkills, activeSkills []*skills.Skill) {
	builtin, builtinStates := skills.DiscoverBuiltinWithStates()
	discovered := append([]*skills.Skill(nil), builtin...)

	var userStates []*skills.SkillState
	var userPaths []string

	opts := cfg.Config().Options
	if opts != nil && len(opts.SkillsPaths) > 0 {
		userPaths = make([]string, 0, len(opts.SkillsPaths))
		for _, pth := range opts.SkillsPaths {
			expanded := home.Long(pth)
			if strings.HasPrefix(expanded, "$") {
				if resolved, err := cfg.Resolver().ResolveValue(expanded); err == nil {
					expanded = resolved
				}
			}
			userPaths = append(userPaths, expanded)
		}
		var userSkills []*skills.Skill
		userSkills, userStates = skills.DiscoverWithStates(userPaths)
		discovered = append(discovered, userSkills...)
	}

	allSkills = skills.Deduplicate(discovered)
	var disabledSkills []string
	if opts != nil {
		disabledSkills = opts.DisabledSkills
	}
	activeSkills = skills.Filter(allSkills, disabledSkills)

	allStates := append([]*skills.SkillState(nil), builtinStates...)
	allStates = append(allStates, userStates...)

	allStates = skills.DeduplicateStates(allStates)

	slices.SortStableFunc(allStates, func(a, b *skills.SkillState) int {
		return strings.Compare(strings.ToLower(a.Path), strings.ToLower(b.Path))
	})
	skills.SetLatestStates(allStates)
	skills.PublishStates(allStates)

	logDiscoveryStats(builtin, builtinStates, userStates, userPaths, allSkills, activeSkills, disabledSkills)
	return allSkills, activeSkills
}

// logTurnSkillUsage emits a per-turn diagnostic line showing which skills
// (if any) were loaded during this turn and which looked relevant based on
// a cheap keyword match against the user prompt. The goal is to surface
// "should-have-loaded but didn't" situations for later analysis.
//
// Logged at Info level under component=skills; heavy fields are elided when
// there is nothing interesting to report.
func logTurnSkillUsage(
	sessionID string,
	prompt string,
	activeSkills []*skills.Skill,
	tracker *skills.Tracker,
	before []string,
) {
	if tracker == nil || len(activeSkills) == 0 {
		return
	}

	after := tracker.LoadedNames()

	beforeSet := make(map[string]bool, len(before))
	for _, n := range before {
		beforeSet[n] = true
	}
	var loadedThisTurn []string
	for _, n := range after {
		if !beforeSet[n] {
			loadedThisTurn = append(loadedThisTurn, n)
		}
	}

	slog.Info("Skill turn summary",
		"component", "skills",
		"session_id", sessionID,
		"prompt_len", len(prompt),
		"active_total", len(activeSkills),
		"loaded_total", len(after),
		"loaded_this_turn", loadedThisTurn,
	)
}

// logDiscoveryStats emits a single structured log line summarising skill
// discovery for the current session. It is intentionally low-volume: one
// line per session start.
func logDiscoveryStats(
	builtin []*skills.Skill,
	builtinStates, userStates []*skills.SkillState,
	userPaths []string,
	allSkills, activeSkills []*skills.Skill,
	disabled []string,
) {
	countErrors := func(states []*skills.SkillState) int {
		n := 0
		for _, s := range states {
			if s.State == skills.StateError {
				n++
			}
		}
		return n
	}

	userOK := 0
	for _, s := range userStates {
		if s.State == skills.StateNormal {
			userOK++
		}
	}

	activeNames := make([]string, 0, len(activeSkills))
	for _, s := range activeSkills {
		activeNames = append(activeNames, s.Name)
	}

	xml := skills.ToPromptXML(activeSkills)

	slog.Info("Skill discovery complete",
		"component", "skills",
		"builtin_ok", len(builtin),
		"builtin_errors", countErrors(builtinStates),
		"user_ok", userOK,
		"user_errors", countErrors(userStates),
		"user_paths", len(userPaths),
		"deduped_total", len(allSkills),
		"active", len(activeSkills),
		"disabled", len(disabled),
		"prompt_bytes", len(xml),
		"prompt_tok_est", skills.ApproxTokenCount(xml),
		"active_names", activeNames,
	)
}
