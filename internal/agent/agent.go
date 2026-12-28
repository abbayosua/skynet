// Package agent is the core orchestration layer for SkyNet AI agents.
//
// It provides session-based AI agent functionality for managing
// conversations, tool execution, and message handling. It coordinates
// interactions between language models, messages, sessions, and tools while
// handling features like automatic summarization, queuing, and token
// management.
package agent

import (
	"cmp"
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy"
	"charm.land/fantasy/providers/anthropic"
	"charm.land/fantasy/providers/bedrock"
	"charm.land/fantasy/providers/google"
	"charm.land/fantasy/providers/openai"
	"charm.land/fantasy/providers/openrouter"
	"charm.land/fantasy/providers/vercel"
	"charm.land/lipgloss/v2"
	"github.com/abbayosua/skynet/internal/agent/hyper"
	"github.com/abbayosua/skynet/internal/agent/notify"
	"github.com/abbayosua/skynet/internal/agent/tools"
	"github.com/abbayosua/skynet/internal/agent/tools/mcp"
	"github.com/abbayosua/skynet/internal/config"
	"github.com/abbayosua/skynet/internal/csync"
	"github.com/abbayosua/skynet/internal/message"
	"github.com/abbayosua/skynet/internal/pubsub"
	"github.com/abbayosua/skynet/internal/session"
	"github.com/abbayosua/skynet/internal/stringext"
	"github.com/abbayosua/skynet/internal/version"
	"github.com/charmbracelet/x/exp/charmtone"
)

const (
	DefaultSessionName = "Untitled Session"

	// Constants for auto-summarization thresholds
	largeContextWindowThreshold = 200_000
	largeContextWindowBuffer    = 20_000
	smallContextWindowRatio     = 0.2
)

func isDeepSeekCacheModel(m Model) bool {
	idLower := strings.ToLower(m.CatwalkCfg.ID)
	providerLower := strings.ToLower(m.ModelCfg.Provider)
	modelLower := strings.ToLower(m.ModelCfg.Model)
	if strings.Contains(idLower, "deepseek") || strings.Contains(providerLower, "deepseek") || strings.Contains(modelLower, "deepseek") || strings.Contains(idLower, "mimo") || strings.Contains(providerLower, "mimo") || strings.Contains(modelLower, "mimo") {
		return true
	}
	// All opencode and MuseV1Responses providers benefit from stable prefix (Date fixed, GitStatus branch-only) + lower summarize threshold
	return strings.HasPrefix(providerLower, "opencode") || providerLower == "musev1responses"
}

var userAgent = fmt.Sprintf("SkyNet/%s", version.Version)

//go:embed templates/title.md
var titlePrompt []byte

//go:embed templates/summary.md
var summaryPrompt []byte

// Used to remove <think> tags from generated titles.
var (
	thinkTagRegex       = regexp.MustCompile(`(?s)<think>.*?</think>`)
	orphanThinkTagRegex = regexp.MustCompile(`</?think>`)
)

type SessionAgentCall struct {
	SessionID        string
	Prompt           string
	ProviderOptions  fantasy.ProviderOptions
	Attachments      []message.Attachment
	MaxOutputTokens  int64
	Temperature      *float64
	TopP             *float64
	TopK             *int64
	FrequencyPenalty *float64
	PresencePenalty  *float64
	NonInteractive   bool
	// EnableRalphLoop forces Ralph Loop on for this call, regardless of config.
	// Used by the /ralph-loop trigger in the coordinator.
	EnableRalphLoop bool
}

type SessionAgent interface {
	Run(context.Context, SessionAgentCall) (*fantasy.AgentResult, error)
	SetModels(large Model, small Model)
	SetTools(tools []fantasy.AgentTool)
	SetSystemPrompt(systemPrompt string)
	// SetAutonomousMode toggles autonomous mode (auto-continuation after each
	// turn until a completion marker is emitted).
	SetAutonomousMode(enabled bool)
	Cancel(sessionID string)
	CancelAll()
	IsSessionBusy(sessionID string) bool
	IsBusy() bool
	QueuedPrompts(sessionID string) int
	QueuedPromptsList(sessionID string) []string
	ClearQueue(sessionID string)
	Summarize(context.Context, string, fantasy.ProviderOptions) error
	Model() Model
	// EnqueuePrompt adds a prompt to the session's message queue.
	// The prompt will be processed on the next Run() cycle. Used by
	// background agent completion notifications to trigger the main agent.
	EnqueuePrompt(sessionID, prompt string)
	// SetAnswerShort toggles the "answer short" directive at runtime.
	SetAnswerShort(enabled bool)
	// AnswerShort reports whether the "answer short" directive is active.
	AnswerShort() bool
	// SetAnswerShortPrompt updates the directive text appended to prompts
	// when answer_short is enabled.
	SetAnswerShortPrompt(prompt string)
	// AnswerShortPrompt returns the current directive text.
	AnswerShortPrompt() string
	// SetAutoCompactTokens sets the auto-compact threshold for a session.
	// A positive value compacts at an exact token count; zero disables
	// custom compaction for the session (context-window default).
	SetAutoCompactTokens(sessionID string, tokens int64)
	// AutoCompactTokens returns the custom threshold for a session, or
	// zero when disabled (default behavior).
	AutoCompactTokens(sessionID string) int64
}

type Model struct {
	Model      fantasy.LanguageModel
	CatwalkCfg catwalk.Model
	ModelCfg   config.SelectedModel
	FlatRate   bool
}

type sessionAgent struct {
	largeModel         *csync.Value[Model]
	smallModel         *csync.Value[Model]
	systemPromptPrefix *csync.Value[string]
	systemPrompt       *csync.Value[string]
	tools              *csync.Slice[fantasy.AgentTool]

	isSubAgent          bool
	sessions            session.Service
	messages            message.Service
	enableAutoSummarize bool
	// autoCompactTokens stores the custom auto-compact threshold per
	// session ID. Sessions without an entry use the context-window based
	// default compaction.
	autoCompactTokens *csync.Map[string, int64]
	isYolo            bool
	notify            pubsub.Publisher[notify.Notification]
	answerShort       *csync.Value[bool]
	answerShortPrompt *csync.Value[string]
	autonomous        *csync.Value[bool]

	messageQueue   *csync.Map[string, []SessionAgentCall]
	activeRequests *csync.Map[string, context.CancelFunc]
	ralphLoop      *ralphLoopState

	currentActivity *csync.Map[string, string]
}

type ralphLoopState struct {
	config       config.RalphLoop
	iterations   *csync.Map[string, int] // sessionID -> iteration count
	maxIteration int
}

type SessionAgentOptions struct {
	LargeModel          Model
	SmallModel          Model
	SystemPromptPrefix  string
	SystemPrompt        string
	IsSubAgent          bool
	EnableAutoSummarize bool
	IsYolo              bool
	Sessions            session.Service
	Messages            message.Service
	Tools               []fantasy.AgentTool
	Notify              pubsub.Publisher[notify.Notification]
	RalphLoop           *config.RalphLoop
	AnswerShort         bool
	AnswerShortPrompt   string
}

func NewSessionAgent(
	opts SessionAgentOptions,
) SessionAgent {
	return &sessionAgent{
		largeModel:          csync.NewValue(opts.LargeModel),
		smallModel:          csync.NewValue(opts.SmallModel),
		systemPromptPrefix:  csync.NewValue(opts.SystemPromptPrefix),
		systemPrompt:        csync.NewValue(opts.SystemPrompt),
		isSubAgent:          opts.IsSubAgent,
		sessions:            opts.Sessions,
		messages:            opts.Messages,
		enableAutoSummarize: opts.EnableAutoSummarize,
		tools:               csync.NewSliceFrom(opts.Tools),
		isYolo:              opts.IsYolo,
		notify:              opts.Notify,
		messageQueue:        csync.NewMap[string, []SessionAgentCall](),
		activeRequests:      csync.NewMap[string, context.CancelFunc](),
		autoCompactTokens:   csync.NewMap[string, int64](),
		ralphLoop:           newRalphLoopState(opts.RalphLoop),
		answerShort:         csync.NewValue(opts.AnswerShort),
		answerShortPrompt:   csync.NewValue(opts.AnswerShortPrompt),
		autonomous:          csync.NewValue(false),
		currentActivity:     csync.NewMap[string, string](),
	}
}

func newRalphLoopState(cfg *config.RalphLoop) *ralphLoopState {
	if cfg == nil {
		return &ralphLoopState{
			config:     config.RalphLoop{Enabled: false},
			iterations: csync.NewMap[string, int](),
		}
	}
	maxIter := cfg.MaxIterations
	if maxIter <= 0 {
		maxIter = 100
	}
	return &ralphLoopState{
		config:       *cfg,
		iterations:   csync.NewMap[string, int](),
		maxIteration: maxIter,
	}
}

// decideAutoSummarize contains the single rule deciding whether the agent
// stops the current turn to summarize first. Summarization is always opt-in:
// the user enables it in config, sets a per-session auto-compact threshold,
// or the payload no longer fits the model's context window (in which case the
// provider would reject the request anyway).
func decideAutoSummarize(enabled bool, customThreshold, estimatedTokens, sessionTokens, contextWindow int64, cacheModel bool) bool {
	if !enabled {
		return false
	}
	// A per-session auto-compact threshold takes precedence over the
	// context-window heuristics below. It is set by --auto-compact and
	// by the UI compaction controls.
	if customThreshold > 0 {
		return estimatedTokens >= customThreshold
	}
	// If context window is unknown (0), skip auto-summarize
	// to avoid immediately truncating custom/local models.
	if contextWindow == 0 {
		return false
	}
	tokens := estimatedTokens
	if tokens == 0 {
		tokens = sessionTokens
	}
	if tokens >= contextWindow {
		// The payload no longer fits: summarize first instead of
		// sending a request the provider is guaranteed to reject.
		return true
	}
	remaining := contextWindow - tokens
	var threshold int64
	if contextWindow > largeContextWindowThreshold {
		threshold = largeContextWindowBuffer
	} else {
		// For DeepSeek and other prefix-cache models, keep threshold small (10%)
		// to maximize cache hit (prefix reuse). DeepSeek's 128k with 20% caused
		// summarize at 102k, cutting prefix and forcing miss. With 10%, summarize at 115k,
		// keeping 90% prefix stable for 50x cheaper hit ($0.0028 vs $0.14).
		ratio := smallContextWindowRatio
		if cacheModel {
			ratio = 0.1
		}
		threshold = int64(float64(contextWindow) * ratio)
	}
	return remaining <= threshold
}

func (a *sessionAgent) Run(ctx context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
	// Append the "answer short" directive to every prompt sent to the
	// model when enabled via options.answer_short. The directive text is
	// configurable via options.answer_short_prompt.
	if a.answerShort.Get() && call.Prompt != "" {
		directive := strings.TrimSpace(a.answerShortPrompt.Get())
		if directive == "" {
			directive = config.DefaultAnswerShortPrompt()
		}
		call.Prompt = strings.TrimSpace(call.Prompt) + "\n\n- " + directive
	}
	if call.Prompt == "" && !message.ContainsTextAttachment(call.Attachments) {
		return nil, ErrEmptyPrompt
	}
	if call.SessionID == "" {
		return nil, ErrSessionMissing
	}

	// Queue the message if busy
	if a.IsSessionBusy(call.SessionID) {
		existing, ok := a.messageQueue.Get(call.SessionID)
		if !ok {
			existing = []SessionAgentCall{}
		}
		existing = append(existing, call)
		a.messageQueue.Set(call.SessionID, existing)
		return nil, nil
	}

	// Copy mutable fields under lock to avoid races with SetTools/SetModels.
	agentTools := a.tools.Copy()
	largeModel := a.largeModel.Get()
	systemPrompt := a.systemPrompt.Get()
	promptPrefix := a.systemPromptPrefix.Get()
	var instructions strings.Builder

	for _, server := range mcp.GetStates() {
		if server.State != mcp.StateConnected {
			continue
		}
		if s := server.Client.InitializeResult().Instructions; s != "" {
			instructions.WriteString(s)
			instructions.WriteString("\n\n")
		}
	}

	if s := instructions.String(); s != "" {
		systemPrompt += "\n\n<mcp-instructions>\n" + s + "\n</mcp-instructions>"
	}

	if len(agentTools) > 0 {
		// Add Anthropic caching to the last tool.
		agentTools[len(agentTools)-1].SetProviderOptions(a.getCacheControlOptions())
	}

	agentOpts := []fantasy.AgentOption{
		fantasy.WithSystemPrompt(systemPrompt),
		fantasy.WithTools(agentTools...),
		fantasy.WithUserAgent(userAgent),
	}
	if shouldUseArgsRepair(largeModel.ModelCfg.Provider) {
		agentOpts = append(agentOpts, fantasy.WithRepairToolCall(repairToolCallArgs))
	}
	agent := fantasy.NewAgent(largeModel.Model, agentOpts...)

	sessionLock := sync.Mutex{}
	currentSession, err := a.sessions.Get(ctx, call.SessionID)
	if err != nil {
		return nil, fmt.Errorf("failed to get session: %w", err)
	}

	msgs, err := a.getSessionMessages(ctx, currentSession)
	if err != nil {
		return nil, fmt.Errorf("failed to get session messages: %w", err)
	}

	var wg sync.WaitGroup
	// Generate title if first message.
	if len(msgs) == 0 {
		titleCtx := ctx // Copy to avoid race with ctx reassignment below.
		wg.Go(func() {
			a.generateTitle(titleCtx, call.SessionID, call.Prompt)
		})
	}
	defer wg.Wait()

	// Deduplicate and clean up failed previous turn on retry to avoid
	// history pollution. When coordinator auto-retries on transient network
	// errors (e.g. "no such host", "broken pipe") or user manually retries
	// after a network failure, the DB already contains the previous user
	// prompt + error assistant. Without cleanup, each retry would either
	// create a duplicate user message or send polluted history (user + error
	// + duplicate prompt) causing LLM confusion and requiring multiple
	// manual retries.
	if len(msgs) >= 2 {
		last := msgs[len(msgs)-1]
		secondLast := msgs[len(msgs)-2]
		if secondLast.Role == message.User && last.Role == message.Assistant && strings.TrimSpace(secondLast.Content().Text) == strings.TrimSpace(call.Prompt) {
			fr := last.FinishReason()
			isError := fr == message.FinishReasonError || fr == message.FinishReasonCanceled || fr == message.FinishReasonUnknown
			if isError || strings.Contains(strings.ToLower(last.Content().Text), "provider error") || strings.Contains(strings.ToLower(last.Content().Text), "error:") {
				// Clean up failed turn so retry is clean (like original request).
				_ = a.messages.Delete(ctx, last.ID)
				_ = a.messages.Delete(ctx, secondLast.ID)
				msgs = msgs[:len(msgs)-2]
				slog.Debug("Cleaned up previous failed turn for retry", "session_id", call.SessionID)
			}
		}
	}
	// Also handle orphaned duplicate user with no assistant yet.
	if len(msgs) > 0 && msgs[len(msgs)-1].Role == message.User && strings.TrimSpace(msgs[len(msgs)-1].Content().Text) == strings.TrimSpace(call.Prompt) {
		_ = a.messages.Delete(ctx, msgs[len(msgs)-1].ID)
		msgs = msgs[:len(msgs)-1]
		slog.Debug("Cleaned up duplicate user message", "session_id", call.SessionID)
	}

	_, err = a.createUserMessage(ctx, call)
	if err != nil {
		return nil, err
	}

	// Add the session to the context.
	ctx = context.WithValue(ctx, tools.SessionIDContextKey, call.SessionID)

	genCtx, cancel := context.WithCancel(ctx)
	a.activeRequests.Set(call.SessionID, cancel)

	defer cancel()
	defer a.activeRequests.Del(call.SessionID)
	// Drain any debounced message updates before returning. message.Service
	// already flushes synchronously on terminal updates, but a defer here
	// guarantees the contract at every Run exit (success, error, panic
	// recovery upstream) without callers needing to know.
	defer func() {
		if flushErr := a.messages.FlushAll(ctx); flushErr != nil {
			slog.Error("Failed to flush pending message updates after run", "error", flushErr)
		}
	}()

	history, files := a.preparePrompt(msgs, largeModel.CatwalkCfg.SupportsImages, true, call.Attachments...)

	startTime := time.Now()
	a.eventPromptSent(call.SessionID)

	var currentAssistant *message.Message
	// lastInputEstimate is the estimated token size of the payload sent in
	// the current step. Provider usage only reflects the last successful
	// request, so a session grown large through tool results would otherwise
	// never reach the compaction threshold.
	var lastInputEstimate int64
	var shouldSummarize bool
	// Don't send MaxOutputTokens if 0 — some providers (e.g. LM Studio) reject it
	var maxOutputTokens *int64
	if call.MaxOutputTokens > 0 {
		maxOutputTokens = &call.MaxOutputTokens
	}
	result, err := agent.Stream(genCtx, fantasy.AgentStreamCall{
		Prompt:           message.PromptWithTextAttachments(call.Prompt, call.Attachments),
		Files:            files,
		Messages:         history,
		ProviderOptions:  call.ProviderOptions,
		MaxOutputTokens:  maxOutputTokens,
		TopP:             call.TopP,
		Temperature:      call.Temperature,
		PresencePenalty:  call.PresencePenalty,
		TopK:             call.TopK,
		FrequencyPenalty: call.FrequencyPenalty,
		MaxRetries:       getMaxRetries(largeModel),
		PrepareStep: func(callContext context.Context, options fantasy.PrepareStepFunctionOptions) (_ context.Context, prepared fantasy.PrepareStepResult, err error) {
			prepared.Messages = options.Messages
			for i := range prepared.Messages {
				prepared.Messages[i].ProviderOptions = nil
			}

			// Use latest tools (updated by SetTools when MCP tools change).
			prepared.Tools = a.tools.Copy()

			queuedCalls, _ := a.messageQueue.Get(call.SessionID)
			a.messageQueue.Del(call.SessionID)
			for _, queued := range queuedCalls {
				userMessage, createErr := a.createUserMessage(callContext, queued)
				if createErr != nil {
					return callContext, prepared, createErr
				}
				prepared.Messages = append(prepared.Messages, userMessage.ToAIMessage()...)
			}

			// Inject background agent completion notifications.
			if notifications := tools.GetBackgroundNotifications(call.SessionID); len(notifications) > 0 {
				for _, n := range notifications {
					prepared.Messages = append(prepared.Messages, fantasy.NewUserMessage(n))
				}
			}

			prepared.Messages = a.workaroundProviderMediaLimitations(prepared.Messages, largeModel)
			lastInputEstimate = estimateMessagesTokens(prepared.Messages)

			lastSystemRoleInx := 0
			systemMessageUpdated := false
			for i, msg := range prepared.Messages {
				// Only add cache control to the last message.
				if msg.Role == fantasy.MessageRoleSystem {
					lastSystemRoleInx = i
				} else if !systemMessageUpdated {
					prepared.Messages[lastSystemRoleInx].ProviderOptions = a.getCacheControlOptions()
					systemMessageUpdated = true
				}
				// Than add cache control to the last 2 messages.
				if i > len(prepared.Messages)-3 {
					prepared.Messages[i].ProviderOptions = a.getCacheControlOptions()
				}
			}

			if promptPrefix != "" {
				prepared.Messages = append([]fantasy.Message{fantasy.NewSystemMessage(promptPrefix)}, prepared.Messages...)
			}

			var assistantMsg message.Message
			assistantMsg, err = a.messages.Create(callContext, call.SessionID, message.CreateMessageParams{
				Role:     message.Assistant,
				Parts:    []message.ContentPart{},
				Model:    largeModel.ModelCfg.Model,
				Provider: largeModel.ModelCfg.Provider,
			})
			if err != nil {
				return callContext, prepared, err
			}
			callContext = context.WithValue(callContext, tools.MessageIDContextKey, assistantMsg.ID)
			callContext = context.WithValue(callContext, tools.SupportsImagesContextKey, largeModel.CatwalkCfg.SupportsImages)
			callContext = context.WithValue(callContext, tools.ModelNameContextKey, largeModel.CatwalkCfg.Name)
			callContext = context.WithValue(callContext, tools.ActivityContextKey, func(activity string) {
				a.setCurrentActivity(call.SessionID, activity)
			})
			currentAssistant = &assistantMsg
			return callContext, prepared, err
		},
		OnReasoningStart: func(id string, reasoning fantasy.ReasoningContent) error {
			a.setCurrentActivity(call.SessionID, "Thinking...")
			currentAssistant.AppendReasoningContent(reasoning.Text)
			return a.messages.Update(genCtx, *currentAssistant)
		},
		OnReasoningDelta: func(id string, text string) error {
			currentAssistant.AppendReasoningContent(text)
			return a.messages.Update(genCtx, *currentAssistant)
		},
		OnReasoningEnd: func(id string, reasoning fantasy.ReasoningContent) error {
			// handle anthropic signature
			if anthropicData, ok := reasoning.ProviderMetadata[anthropic.Name]; ok {
				if reasoning, ok := anthropicData.(*anthropic.ReasoningOptionMetadata); ok {
					currentAssistant.AppendReasoningSignature(reasoning.Signature)
				}
			}
			if googleData, ok := reasoning.ProviderMetadata[google.Name]; ok {
				if reasoning, ok := googleData.(*google.ReasoningMetadata); ok {
					currentAssistant.AppendThoughtSignature(reasoning.Signature, reasoning.ToolID)
				}
			}
			if openaiData, ok := reasoning.ProviderMetadata[openai.Name]; ok {
				if reasoning, ok := openaiData.(*openai.ResponsesReasoningMetadata); ok {
					currentAssistant.SetReasoningResponsesData(reasoning)
				}
			}
			if a.notify != nil {
				if txt := strings.TrimSpace(currentAssistant.ReasoningContent().String()); txt != "" {
					if len(txt) > 2000 {
						txt = txt[:2000] + "…"
					}
					a.notify.Publish(pubsub.CreatedEvent, notify.Notification{
						SessionID: call.SessionID,
						Type:      notify.TypeReasoning,
						Activity:  txt,
					})
				}
			}
			currentAssistant.FinishThinking()
			return a.messages.Update(genCtx, *currentAssistant)
		},
		OnTextDelta: func(id string, text string) error {
			a.setCurrentActivity(call.SessionID, "Writing...")
			// Strip leading newline from initial text content. This is is
			// particularly important in non-interactive mode where leading
			// newlines are very visible.
			if len(currentAssistant.Parts) == 0 {
				text = strings.TrimPrefix(text, "\n")
			}

			currentAssistant.AppendContent(text)
			if a.notify != nil {
				a.notify.Publish(pubsub.CreatedEvent, notify.Notification{
					SessionID: call.SessionID,
					Type:      notify.TypeStreamDelta,
					Activity:  currentAssistant.AllText(),
				})
			}
			return a.messages.Update(genCtx, *currentAssistant)
		},
		OnToolInputStart: func(id string, toolName string) error {
			a.setCurrentActivity(call.SessionID, "Running: "+toolName)
			toolCall := message.ToolCall{
				ID:               id,
				Name:             toolName,
				ProviderExecuted: false,
				Finished:         false,
			}
			currentAssistant.AddToolCall(toolCall)
			return a.messages.Update(ctx, *currentAssistant)
		},
		OnRetry: func(err *fantasy.ProviderError, delay time.Duration) {
			slog.Warn("Provider request failed, retrying", providerRetryLogFields(err, delay)...)
		},
		OnToolCall: func(tc fantasy.ToolCallContent) error {
			toolCall := message.ToolCall{
				ID:               tc.ToolCallID,
				Name:             tc.ToolName,
				Input:            tc.Input,
				ProviderExecuted: false,
				Finished:         true,
			}
			currentAssistant.AddToolCall(toolCall)
			// Use parent ctx instead of genCtx to ensure the update succeeds
			// even if the request is canceled mid-stream
			return a.messages.Update(ctx, *currentAssistant)
		},
		OnToolResult: func(result fantasy.ToolResultContent) error {
			toolResult := a.convertToToolResult(result)
			_, createMsgErr := a.messages.Create(ctx, currentAssistant.SessionID, message.CreateMessageParams{
				Role: message.Tool,
				Parts: []message.ContentPart{
					toolResult,
				},
			})
			if a.notify != nil {
				if errPart, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentError](result.Result); ok && errPart.Error != nil {
					errText := errPart.Error.Error()
					if len(errText) > 200 {
						errText = errText[:200] + "…"
					}
					a.notify.Publish(pubsub.CreatedEvent, notify.Notification{
						SessionID: call.SessionID,
						Type:      notify.TypeToolError,
						Activity:  "❌ " + result.ToolName + ": " + errText,
					})
				} else if okText, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentText](result.Result); ok && strings.TrimSpace(okText.Text) != "" {
					out := strings.TrimSpace(okText.Text)
					if len(out) > 1000 {
						out = out[:1000] + "…"
					}
					a.notify.Publish(pubsub.CreatedEvent, notify.Notification{
						SessionID: call.SessionID,
						Type:      notify.TypeToolOutput,
						Activity:  "🔧 " + result.ToolName + ": " + out,
					})
				}
			}
			return createMsgErr
		},
		OnStepFinish: func(stepResult fantasy.StepResult) error {
			a.setCurrentActivity(call.SessionID, "Processing...")
			finishReason := message.FinishReasonUnknown
			switch stepResult.FinishReason {
			case fantasy.FinishReasonLength:
				finishReason = message.FinishReasonMaxTokens
			case fantasy.FinishReasonStop:
				finishReason = message.FinishReasonEndTurn
			case fantasy.FinishReasonToolCalls:
				finishReason = message.FinishReasonToolUse
			}
			// If a tool result halted the turn (e.g. a hook halt or a
			// permission denial), the step ends on FinishReasonToolCalls but
			// the model will not be called again. Treat it as the end of the
			// turn so the UI can render the assistant footer.
			if finishReason == message.FinishReasonToolUse {
				for _, tr := range stepResult.Content.ToolResults() {
					if tr.StopTurn {
						finishReason = message.FinishReasonEndTurn
						break
					}
				}
			}
			currentAssistant.AddFinish(finishReason, "", "")
			sessionLock.Lock()
			defer sessionLock.Unlock()

			updatedSession, getSessionErr := a.sessions.Get(ctx, call.SessionID)
			if getSessionErr != nil {
				return getSessionErr
			}
			a.updateSessionUsage(largeModel, &updatedSession, stepResult.Usage, a.openrouterCost(stepResult.ProviderMetadata))
			_, sessionErr := a.sessions.Save(ctx, updatedSession)
			if sessionErr != nil {
				return sessionErr
			}
			currentSession = updatedSession
			return a.messages.Update(genCtx, *currentAssistant)
		},
		StopWhen: []fantasy.StopCondition{
			func(_ []fantasy.StepResult) bool {
				if decideAutoSummarize(
					a.enableAutoSummarize,
					a.AutoCompactTokens(call.SessionID),
					lastInputEstimate,
					currentSession.CompletionTokens+currentSession.PromptTokens,
					int64(largeModel.CatwalkCfg.ContextWindow),
					isDeepSeekCacheModel(largeModel),
				) {
					shouldSummarize = true
					return true
				}
				return false
			},
			func(steps []fantasy.StepResult) bool {
				return hasRepeatedToolCalls(steps, loopDetectionWindowSize, loopDetectionMaxRepeats)
			},
		},
	})

	// Clear activity when processing completes.
	a.setCurrentActivity(call.SessionID, "")

	// Publish final assistant content for Telegram activity mirror.
	// This is a more reliable delivery path than the message pubsub
	// (mirrorMessagesToTelegram) which can drop events under contention.
	if currentAssistant != nil && err == nil && a.notify != nil {
		content := currentAssistant.AllText()
		if content != "" {
			// Annotate canceled turns so Telegram users know the answer
			// may be incomplete.
			fp := currentAssistant.FinishPart()
			if fp != nil && fp.Reason == message.FinishReasonCanceled {
				content += "\n\n_(dibatalkan)_"
			}
			a.notify.Publish(pubsub.CreatedEvent, notify.Notification{
				SessionID: call.SessionID,
				Type:      notify.TypeAgentResponded,
				Activity:  content,
			})
		}
	}

	a.eventPromptResponded(call.SessionID, time.Since(startTime).Truncate(time.Second))

	if err != nil {
		isHyper := largeModel.ModelCfg.Provider == hyper.Name
		isCancelErr := errors.Is(err, context.Canceled)
		if currentAssistant == nil {
			return result, err
		}
		// Ensure we finish thinking on error to close the reasoning state.
		currentAssistant.FinishThinking()
		toolCalls := currentAssistant.ToolCalls()
		// INFO: we use the parent context here because the genCtx has been cancelled.
		msgs, createErr := a.messages.List(ctx, currentAssistant.SessionID)
		if createErr != nil {
			return nil, createErr
		}
		for _, tc := range toolCalls {
			if !tc.Finished {
				tc.Finished = true
				tc.Input = "{}"
				currentAssistant.AddToolCall(tc)
				updateErr := a.messages.Update(ctx, *currentAssistant)
				if updateErr != nil {
					return nil, updateErr
				}
			}

			found := false
			for _, msg := range msgs {
				if msg.Role == message.Tool {
					for _, tr := range msg.ToolResults() {
						if tr.ToolCallID == tc.ID {
							found = true
							break
						}
					}
				}
				if found {
					break
				}
			}
			if found {
				continue
			}
			content := "There was an error while executing the tool"
			if isCancelErr {
				content = "Error: user cancelled assistant tool calling"
			}
			toolResult := message.ToolResult{
				ToolCallID: tc.ID,
				Name:       tc.Name,
				Content:    content,
				IsError:    true,
			}
			_, createErr = a.messages.Create(ctx, currentAssistant.SessionID, message.CreateMessageParams{
				Role: message.Tool,
				Parts: []message.ContentPart{
					toolResult,
				},
			})
			if createErr != nil {
				return nil, createErr
			}
		}
		var fantasyErr *fantasy.Error
		var providerErr *fantasy.ProviderError
		const defaultTitle = "Provider Error"
		linkStyle := lipgloss.NewStyle().Foreground(charmtone.Guac).Underline(true)
		if isCancelErr {
			currentAssistant.AddFinish(message.FinishReasonCanceled, "User canceled request", "")
		} else if isHyper && errors.As(err, &providerErr) && providerErr.StatusCode == http.StatusUnauthorized {
			currentAssistant.AddFinish(message.FinishReasonError, "Unauthorized", `Please re-authenticate with Hyper. You can also run "crush auth" to re-authenticate.`)
			if a.notify != nil {
				a.notify.Publish(pubsub.CreatedEvent, notify.Notification{
					SessionID:    call.SessionID,
					SessionTitle: currentSession.Title,
					Type:         notify.TypeReAuthenticate,
					ProviderID:   largeModel.ModelCfg.Provider,
				})
			}
		} else if isHyper && errors.As(err, &providerErr) && providerErr.StatusCode == http.StatusPaymentRequired {
			url := hyper.BaseURL()
			link := linkStyle.Hyperlink(url, "id=hyper").Render(url)
			currentAssistant.AddFinish(message.FinishReasonError, "No credits", "You're out of credits. Add more at "+link)
		} else if errors.As(err, &providerErr) {
			if providerErr.Message == "The requested model is not supported." {
				url := "https://github.com/settings/copilot/features"
				link := linkStyle.Hyperlink(url, "id=copilot").Render(url)
				currentAssistant.AddFinish(
					message.FinishReasonError,
					"Copilot model not enabled",
					fmt.Sprintf("%q is not enabled in Copilot. Go to the following page to enable it. Then, wait 5 minutes before trying again. %s", largeModel.CatwalkCfg.Name, link),
				)
			} else {
				currentAssistant.AddFinish(message.FinishReasonError, cmp.Or(stringext.Capitalize(providerErr.Title), defaultTitle), providerErr.Message)
			}
		} else if errors.As(err, &fantasyErr) {
			currentAssistant.AddFinish(message.FinishReasonError, cmp.Or(stringext.Capitalize(fantasyErr.Title), defaultTitle), fantasyErr.Message)
		} else {
			currentAssistant.AddFinish(message.FinishReasonError, defaultTitle, err.Error())
		}
		// Note: we use the parent context here because the genCtx has been
		// cancelled.
		updateErr := a.messages.Update(ctx, *currentAssistant)
		if updateErr != nil {
			return nil, updateErr
		}
		if !isCancelErr && a.notify != nil {
			a.notify.Publish(pubsub.CreatedEvent, notify.Notification{
				SessionID:    call.SessionID,
				SessionTitle: currentSession.Title,
				Type:         notify.TypeAgentError,
				Activity:     err.Error(),
			})
		}
		return nil, err
	}

	if shouldSummarize {
		a.activeRequests.Del(call.SessionID)
		if summarizeErr := a.Summarize(genCtx, call.SessionID, call.ProviderOptions); summarizeErr != nil {
			return nil, summarizeErr
		}
		// If the agent wasn't done...
		if len(currentAssistant.ToolCalls()) > 0 {
			existing, ok := a.messageQueue.Get(call.SessionID)
			if !ok {
				existing = []SessionAgentCall{}
			}
			call.Prompt = fmt.Sprintf("The previous session was interrupted because it got too long, the initial user request was: `%s`", call.Prompt)
			existing = append(existing, call)
			a.messageQueue.Set(call.SessionID, existing)
		}
	}

	// Release active request before publishing the notification.
	// TUI handlers poll IsSessionBusy() and only re-evaluate when a
	// tea.Msg arrives, so the cleanup must precede the notify or
	// subscribers see stale busy state at the moment of receipt.
	a.activeRequests.Del(call.SessionID)
	cancel()

	// Send notification that agent has finished its turn (skip for
	// nested/non-interactive sessions). Carry a preview of the final
	// answer so the UI can surface it in the notification.
	if !call.NonInteractive && a.notify != nil {
		var answer string
		if currentAssistant != nil {
			answer = currentAssistant.Content().Text
		}
		a.notify.Publish(pubsub.CreatedEvent, notify.Notification{
			SessionID:    call.SessionID,
			SessionTitle: currentSession.Title,
			Type:         notify.TypeAgentFinished,
			Activity:     answer,
		})
	}

	// Ralph Loop: auto-continuation until task completion.
	// Active when configured, or when triggered via /ralph-loop command.
	continuedByRalph := false
	ralphEnabled := a.ralphLoop != nil && !call.NonInteractive &&
		(a.ralphLoop.config.Enabled || call.EnableRalphLoop)
	if ralphEnabled {
		if a.shouldContinueRalphLoop(result, call) {
			iter, _ := a.ralphLoop.iterations.Get(call.SessionID)
			iter++
			a.ralphLoop.iterations.Set(call.SessionID, iter)
			continueCall := call
			continueCall.Prompt = fmt.Sprintf(
				"Continue working on the original task. The original request was: %s\n\n"+
					"Check your todo list. If any todo items remain pending or in-progress, "+
					"you must continue working on them before declaring completion.\n\n"+
					"If you have COMPLETED the task (all todos verified done), respond with: "+
					"<promise>DONE</promise>\n"+
					"Do NOT add any other text after the promise tag.",
				call.Prompt,
			)
			// Queue the continuation at the front.
			existing, _ := a.messageQueue.Get(call.SessionID)
			if existing == nil {
				existing = []SessionAgentCall{}
			}
			existing = append([]SessionAgentCall{continueCall}, existing...)
			a.messageQueue.Set(call.SessionID, existing)
			continuedByRalph = true
		}
	}

	// Autonomous mode: auto-continue after every completed turn until the
	// model emits a DONE/BLOCKED marker or the user turns the mode off.
	// User messages already in the queue stay ahead of the continuation.
	if !continuedByRalph && !call.NonInteractive && a.autonomous.Get() &&
		!autoContinueDisabled(ctx) && shouldContinueAutonomous(result) {
		continueCall := call
		continueCall.Prompt = AutonomousContinuePrompt
		existing, _ := a.messageQueue.Get(call.SessionID)
		existing = append(existing, continueCall)
		a.messageQueue.Set(call.SessionID, existing)
	}

	queuedMessages, ok := a.messageQueue.Get(call.SessionID)
	if !ok || len(queuedMessages) == 0 {
		return result, err
	}
	// There are queued messages restart the loop.
	firstQueuedMessage := queuedMessages[0]
	a.messageQueue.Set(call.SessionID, queuedMessages[1:])
	return a.Run(ctx, firstQueuedMessage)
}

// shouldContinueRalphLoop checks whether the Ralph Loop should continue.
// Returns false if the task is complete (detected via completion promise),
// if max iterations reached, or if there was an error.
//
// Logic:
//   - FinishReasonToolCalls → agent is in an active tool-call loop (handled by the
//     fantasy framework). Do NOT inject a redundant continuation.
//   - FinishReasonStop → agent finished its turn naturally. This is the main case
//     where continuation may be needed if the task isn't done.
//   - Other finish reasons (length, content-filter, error) → do not continue.
func (a *sessionAgent) shouldContinueRalphLoop(result *fantasy.AgentResult, call SessionAgentCall) bool {
	if result == nil {
		return false
	}

	// Check for explicit completion promise.
	content := result.Response.Content.Text()
	if strings.Contains(content, "<promise>DONE</promise>") {
		return false
	}

	// Only continue on FinishReasonStop — agent finished its turn naturally
	// but may not be done with the task.
	if result.Response.FinishReason != fantasy.FinishReasonStop {
		return false
	}

	// Check max iterations.
	iter, _ := a.ralphLoop.iterations.Get(call.SessionID)
	if iter >= a.ralphLoop.maxIteration {
		return false
	}

	return true
}

func (a *sessionAgent) Summarize(ctx context.Context, sessionID string, opts fantasy.ProviderOptions) error {
	if a.IsSessionBusy(sessionID) {
		return ErrSessionBusy
	}

	// Copy mutable fields under lock to avoid races with SetModels.
	largeModel := a.largeModel.Get()
	systemPromptPrefix := a.systemPromptPrefix.Get()

	currentSession, err := a.sessions.Get(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("failed to get session: %w", err)
	}
	msgs, err := a.getSessionMessages(ctx, currentSession)
	if err != nil {
		return err
	}
	if len(msgs) == 0 {
		// Nothing to summarize.
		return nil
	}

	aiMsgs, _ := a.preparePrompt(msgs, largeModel.CatwalkCfg.SupportsImages, true)

	genCtx, cancel := context.WithCancel(ctx)
	a.activeRequests.Set(sessionID, cancel)
	defer a.activeRequests.Del(sessionID)
	defer cancel()
	defer func() {
		if flushErr := a.messages.FlushAll(ctx); flushErr != nil {
			slog.Error("Failed to flush pending message updates after summarize", "error", flushErr)
		}
	}()

	agent := fantasy.NewAgent(largeModel.Model,
		fantasy.WithSystemPrompt(string(summaryPrompt)),
		fantasy.WithUserAgent(userAgent),
	)
	summaryMessage, err := a.messages.Create(ctx, sessionID, message.CreateMessageParams{
		Role:             message.Assistant,
		Model:            largeModel.Model.Model(),
		Provider:         largeModel.Model.Provider(),
		IsSummaryMessage: true,
	})
	if err != nil {
		return err
	}

	summaryPromptText := buildSummaryPrompt(currentSession.Todos)

	resp, err := agent.Stream(genCtx, fantasy.AgentStreamCall{
		Prompt:          summaryPromptText,
		Messages:        aiMsgs,
		ProviderOptions: opts,
		PrepareStep: func(callContext context.Context, options fantasy.PrepareStepFunctionOptions) (_ context.Context, prepared fantasy.PrepareStepResult, err error) {
			prepared.Messages = options.Messages
			// Media inside tool results is not accepted by OpenAI-compatible
			// providers (e.g. api.meta.ai muse), which silently drops the
			// part and then rejects the request with "Missing tool response
			// for tool_call_id". The main Run path already reshapes this;
			// summarization needs the same treatment.
			prepared.Messages = a.workaroundProviderMediaLimitations(prepared.Messages, largeModel)
			if systemPromptPrefix != "" {
				prepared.Messages = append([]fantasy.Message{fantasy.NewSystemMessage(systemPromptPrefix)}, prepared.Messages...)
			}
			return callContext, prepared, nil
		},
		OnReasoningDelta: func(id string, text string) error {
			summaryMessage.AppendReasoningContent(text)
			return a.messages.Update(genCtx, summaryMessage)
		},
		OnReasoningEnd: func(id string, reasoning fantasy.ReasoningContent) error {
			// Handle anthropic signature.
			if anthropicData, ok := reasoning.ProviderMetadata["anthropic"]; ok {
				if signature, ok := anthropicData.(*anthropic.ReasoningOptionMetadata); ok && signature.Signature != "" {
					summaryMessage.AppendReasoningSignature(signature.Signature)
				}
			}
			summaryMessage.FinishThinking()
			return a.messages.Update(genCtx, summaryMessage)
		},
		OnTextDelta: func(id, text string) error {
			summaryMessage.AppendContent(text)
			return a.messages.Update(genCtx, summaryMessage)
		},
	})
	if err != nil {
		isCancelErr := errors.Is(err, context.Canceled)
		if isCancelErr {
			// User cancelled summarize we need to remove the summary message.
			deleteErr := a.messages.Delete(ctx, summaryMessage.ID)
			return deleteErr
		}
		// Mark the summary message as finished with an error so the UI
		// stops spinning.
		summaryMessage.AddFinish(message.FinishReasonError, "Summarization Error", err.Error())
		if updateErr := a.messages.Update(ctx, summaryMessage); updateErr != nil {
			return updateErr
		}
		return err
	}

	summaryMessage.AddFinish(message.FinishReasonEndTurn, "", "")
	err = a.messages.Update(genCtx, summaryMessage)
	if err != nil {
		return err
	}

	var openrouterCost *float64
	for _, step := range resp.Steps {
		stepCost := a.openrouterCost(step.ProviderMetadata)
		if stepCost != nil {
			newCost := *stepCost
			if openrouterCost != nil {
				newCost += *openrouterCost
			}
			openrouterCost = &newCost
		}
	}

	a.updateSessionUsage(largeModel, &currentSession, resp.TotalUsage, openrouterCost)

	// Just in case, get just the last usage info.
	usage := resp.Response.Usage
	currentSession.SummaryMessageID = summaryMessage.ID
	// Guard zero usage from overwriting (network error during summarize).
	if usage.OutputTokens != 0 || usage.InputTokens != 0 || usage.CacheReadTokens != 0 || usage.CacheCreationTokens != 0 {
		currentSession.CompletionTokens = usage.OutputTokens
		currentSession.PromptTokens = 0
	}
	_, err = a.sessions.Save(genCtx, currentSession)
	if err != nil {
		return err
	}

	// Release the active request before processing queued messages so that
	// Run() does not see the session as busy.
	a.activeRequests.Del(sessionID)
	cancel()

	// Process any messages that were queued while summarizing.
	queuedMessages, ok := a.messageQueue.Get(sessionID)
	if !ok || len(queuedMessages) == 0 {
		return nil
	}
	firstQueuedMessage := queuedMessages[0]
	a.messageQueue.Set(sessionID, queuedMessages[1:])
	_, qErr := a.Run(ctx, firstQueuedMessage)
	return qErr
}

func (a *sessionAgent) getCacheControlOptions() fantasy.ProviderOptions {
	// SKYNET_DISABLE_ANTHROPIC_CACHE (also checks CRUSH_ for backward compat)
	cacheEnv := os.Getenv("SKYNET_DISABLE_ANTHROPIC_CACHE")
	if cacheEnv == "" {
		cacheEnv = os.Getenv("CRUSH_DISABLE_ANTHROPIC_CACHE")
	}
	if t, _ := strconv.ParseBool(cacheEnv); t {
		return fantasy.ProviderOptions{}
	}
	return fantasy.ProviderOptions{
		anthropic.Name: &anthropic.ProviderCacheControlOptions{
			CacheControl: anthropic.CacheControl{Type: "ephemeral"},
		},
		bedrock.Name: &anthropic.ProviderCacheControlOptions{
			CacheControl: anthropic.CacheControl{Type: "ephemeral"},
		},
		vercel.Name: &anthropic.ProviderCacheControlOptions{
			CacheControl: anthropic.CacheControl{Type: "ephemeral"},
		},
	}
}

func (a *sessionAgent) createUserMessage(ctx context.Context, call SessionAgentCall) (message.Message, error) {
	parts := []message.ContentPart{message.TextContent{Text: call.Prompt}}
	var attachmentParts []message.ContentPart
	for _, attachment := range call.Attachments {
		attachmentParts = append(attachmentParts, message.BinaryContent{Path: attachment.FilePath, MIMEType: attachment.MimeType, Data: attachment.Content})
	}
	parts = append(parts, attachmentParts...)
	msg, err := a.messages.Create(ctx, call.SessionID, message.CreateMessageParams{
		Role:  message.User,
		Parts: parts,
	})
	if err != nil {
		return message.Message{}, fmt.Errorf("failed to create user message: %w", err)
	}
	return msg, nil
}

// sanitizeEmptyNameToolCalls drops tool_call parts whose Name is empty. Such a
// call is invalid for every provider: api.meta.ai rejects the whole request
// with "tool_call function `name` must be non-empty". Because the call is
// removed before the known-tool-call set is built, its paired tool result is
// treated as orphaned and dropped as well, so the history stays consistent.
func sanitizeEmptyNameToolCalls(msgs []message.Message) []message.Message {
	for i := range msgs {
		if msgs[i].Role != message.Assistant {
			continue
		}
		kept := make([]message.ContentPart, 0, len(msgs[i].Parts))
		dropped := false
		for _, part := range msgs[i].Parts {
			tc, ok := part.(message.ToolCall)
			if ok && strings.TrimSpace(tc.Name) == "" {
				dropped = true
				slog.Warn("Dropping tool call with empty name",
					"session_id", msgs[i].SessionID,
					"message_id", msgs[i].ID,
					"tool_call_id", tc.ID,
				)
				continue
			}
			kept = append(kept, part)
		}
		if dropped {
			msgs[i].Parts = kept
		}
	}
	return msgs
}

func (a *sessionAgent) preparePrompt(msgs []message.Message, supportsImages bool, sanitizeHistory bool, attachments ...message.Attachment) ([]fantasy.Message, []fantasy.FilePart) {
	msgs = sanitizeEmptyNameToolCalls(msgs)

	var history []fantasy.Message
	if !a.isSubAgent {
		history = append(history, fantasy.NewUserMessage(
			fmt.Sprintf("<system_reminder>%s</system_reminder>",
				`This is a reminder that your todo list is currently empty. DO NOT mention this to the user explicitly because they are already aware.
If you are working on tasks that would benefit from a todo list please use the "todos" tool to create one.
If not, please feel free to ignore. Again do not mention this message to the user.`,
			),
		))
	}
	// Collect all tool call IDs present in assistant messages and all tool
	// result IDs present in tool messages. This lets us detect both orphaned
	// tool results (result without a call) and orphaned tool calls (call
	// without a result).
	knownToolCallIDs := make(map[string]struct{})
	knownToolResultIDs := make(map[string]struct{})
	for _, m := range msgs {
		switch m.Role {
		case message.Assistant:
			for _, tc := range m.ToolCalls() {
				knownToolCallIDs[tc.ID] = struct{}{}
			}
		case message.Tool:
			for _, tr := range m.ToolResults() {
				knownToolResultIDs[tr.ToolCallID] = struct{}{}
			}
		}
	}

	for _, m := range msgs {
		if len(m.Parts) == 0 {
			continue
		}
		// Assistant message without content or tool calls (cancelled before it returned anything).
		if m.Role == message.Assistant && len(m.ToolCalls()) == 0 && m.Content().Text == "" && m.ReasoningContent().String() == "" {
			continue
		}
		if m.Role == message.Tool {
			if msg, ok := filterOrphanedToolResults(m, knownToolCallIDs); ok {
				history = append(history, msg)
			}
			continue
		}
		aiMsgs := m.ToAIMessage()
		if sanitizeHistory {
			sanitizeInvalidToolCallArgs(aiMsgs)
		}
		if !supportsImages {
			for i := range aiMsgs {
				if aiMsgs[i].Role == fantasy.MessageRoleUser {
					aiMsgs[i].Content = filterFileParts(aiMsgs[i].Content)
				}
			}
		}
		history = append(history, aiMsgs...)

		if m.Role == message.Assistant {
			if msg, ok := syntheticToolResultsForOrphanedCalls(m, knownToolResultIDs); ok {
				history = append(history, msg)
			}
		}
	}

	var files []fantasy.FilePart
	for _, attachment := range attachments {
		if attachment.IsText() {
			continue
		}
		files = append(files, fantasy.FilePart{
			Filename:  attachment.FileName,
			Data:      attachment.Content,
			MediaType: attachment.MimeType,
		})
	}

	history = compactToolResultsForReplay(history)

	// Keep the payload inside the context window even after compaction.
	if cw := int64(a.largeModel.Get().CatwalkCfg.ContextWindow); cw > 0 {
		history = enforceHistoryBudget(history, cw*9/10)
	}

	return history, files
}

// sanitizeInvalidToolCallArgs rewrites ToolCallPart inputs that are not
// valid JSON into "{}" before history is sent to the provider. Strict
// providers (e.g. api.meta.ai) reject the whole request with 400
// "`arguments` must be valid JSON" when a past turn contains a corrupted
// tool_call, permanently locking the session. Repairing in-memory keeps the
// DB untouched so prefix-cache keys stay stable.
func sanitizeInvalidToolCallArgs(msgs []fantasy.Message) {
	for i := range msgs {
		if msgs[i].Role != fantasy.MessageRoleAssistant {
			continue
		}
		for j, part := range msgs[i].Content {
			tc, ok := fantasy.AsMessagePart[fantasy.ToolCallPart](part)
			if !ok {
				continue
			}
			if json.Valid([]byte(tc.Input)) {
				continue
			}
			slog.Warn("Rewriting invalid tool_call arguments to {}",
				"tool_call_id", tc.ToolCallID,
				"tool_name", tc.ToolName,
			)
			tc.Input = "{}"
			msgs[i].Content[j] = tc
		}
	}
}

// filterFileParts removes fantasy.FilePart entries from a slice of message
// parts. Used to strip image attachments from historical user messages when
// the current model does not support them.
func filterFileParts(parts []fantasy.MessagePart) []fantasy.MessagePart {
	filtered := make([]fantasy.MessagePart, 0, len(parts))
	for _, part := range parts {
		if _, ok := fantasy.AsMessagePart[fantasy.FilePart](part); ok {
			continue
		}
		filtered = append(filtered, part)
	}
	return filtered
}

// filterOrphanedToolResults converts a tool message to a fantasy.Message,
// dropping any tool result parts whose tool_call_id has no matching tool call
// in the known set. An orphaned result causes API validation to fail on every
// subsequent turn, permanently locking the session. Returns the filtered
// message and true if at least one valid part remains.
func filterOrphanedToolResults(m message.Message, knownToolCallIDs map[string]struct{}) (fantasy.Message, bool) {
	aiMsgs := m.ToAIMessage()
	if len(aiMsgs) == 0 {
		return fantasy.Message{}, false
	}
	var validParts []fantasy.MessagePart
	for _, part := range aiMsgs[0].Content {
		tr, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](part)
		if !ok {
			validParts = append(validParts, part)
			continue
		}
		if _, known := knownToolCallIDs[tr.ToolCallID]; known {
			validParts = append(validParts, part)
		} else {
			slog.Warn("Dropping orphaned tool result with no matching tool call",
				"tool_call_id", tr.ToolCallID,
			)
		}
	}
	if len(validParts) == 0 {
		return fantasy.Message{}, false
	}
	msg := aiMsgs[0]
	msg.Content = validParts
	return msg, true
}

// syntheticToolResultsForOrphanedCalls returns a tool message containing
// synthetic tool results for any tool calls in the assistant message that
// have no matching result in knownToolResultIDs. LLM APIs require every
// tool_use to be immediately followed by a tool_result; an interrupted
// session can leave orphaned tool_use blocks that permanently lock the
// conversation. Returns the message and true if any synthetic results were
// produced.
func syntheticToolResultsForOrphanedCalls(m message.Message, knownToolResultIDs map[string]struct{}) (fantasy.Message, bool) {
	var syntheticParts []fantasy.MessagePart
	for _, tc := range m.ToolCalls() {
		if _, hasResult := knownToolResultIDs[tc.ID]; hasResult {
			continue
		}
		slog.Warn("Injecting synthetic tool result for orphaned tool call",
			"tool_call_id", tc.ID,
			"tool_name", tc.Name,
		)
		syntheticParts = append(syntheticParts, fantasy.ToolResultPart{
			ToolCallID: tc.ID,
			Output: fantasy.ToolResultOutputContentError{
				Error: errors.New("tool call was interrupted and did not produce a result, you may retry this call if the result is still needed"),
			},
		})
	}
	if len(syntheticParts) == 0 {
		return fantasy.Message{}, false
	}
	return fantasy.Message{
		Role:    fantasy.MessageRoleTool,
		Content: syntheticParts,
	}, true
}

func (a *sessionAgent) getSessionMessages(ctx context.Context, session session.Session) ([]message.Message, error) {
	msgs, err := a.messages.List(ctx, session.ID)
	if err != nil {
		return nil, fmt.Errorf("failed to list messages: %w", err)
	}

	if session.SummaryMessageID != "" {
		summaryMsgIndex := -1
		for i, msg := range msgs {
			if msg.ID == session.SummaryMessageID {
				summaryMsgIndex = i
				break
			}
		}
		if summaryMsgIndex != -1 {
			msgs = msgs[summaryMsgIndex:]
			msgs[0].Role = message.User
		}
	}
	return msgs, nil
}

// generateTitle generates a session titled based on the initial prompt.
func (a *sessionAgent) generateTitle(ctx context.Context, sessionID string, userPrompt string) {
	if userPrompt == "" {
		return
	}

	smallModel := a.smallModel.Get()
	largeModel := a.largeModel.Get()
	systemPromptPrefix := a.systemPromptPrefix.Get()

	var maxOutputTokens int64 = 40
	if smallModel.CatwalkCfg.CanReason {
		maxOutputTokens = smallModel.CatwalkCfg.DefaultMaxTokens
	}

	newAgent := func(m fantasy.LanguageModel, p []byte, tok int64) fantasy.Agent {
		return fantasy.NewAgent(m,
			fantasy.WithSystemPrompt(string(p)+"\n /no_think"),
			fantasy.WithMaxOutputTokens(tok),
			fantasy.WithUserAgent(userAgent),
		)
	}

	streamCall := fantasy.AgentStreamCall{
		Prompt: fmt.Sprintf("Generate a concise title for the following content:\n\n%s\n <think>\n\n</think>", userPrompt),
		PrepareStep: func(callCtx context.Context, opts fantasy.PrepareStepFunctionOptions) (_ context.Context, prepared fantasy.PrepareStepResult, err error) {
			prepared.Messages = opts.Messages
			if systemPromptPrefix != "" {
				prepared.Messages = append([]fantasy.Message{
					fantasy.NewSystemMessage(systemPromptPrefix),
				}, prepared.Messages...)
			}
			return callCtx, prepared, nil
		},
	}

	// Use the small model to generate the title.
	model := smallModel
	agent := newAgent(model.Model, titlePrompt, maxOutputTokens)
	resp, err := agent.Stream(ctx, streamCall)
	if err == nil {
		// We successfully generated a title with the small model.
		slog.Debug("Generated title with small model")
	} else {
		// It didn't work. Let's try with the big model.
		slog.Error("Error generating title with small model; trying big model", "err", err)
		model = largeModel
		agent = newAgent(model.Model, titlePrompt, maxOutputTokens)
		resp, err = agent.Stream(ctx, streamCall)
		if err == nil {
			slog.Debug("Generated title with large model")
		} else {
			// Welp, the large model didn't work either. Use the default
			// session name and return.
			slog.Error("Error generating title with large model", "err", err)
			saveErr := a.sessions.Rename(ctx, sessionID, DefaultSessionName)
			if saveErr != nil {
				slog.Error("Failed to save session title", "error", saveErr)
			}
			return
		}
	}

	if resp == nil {
		// Actually, we didn't get a response so we can't. Use the default
		// session name and return.
		slog.Error("Response is nil; can't generate title")
		saveErr := a.sessions.Rename(ctx, sessionID, DefaultSessionName)
		if saveErr != nil {
			slog.Error("Failed to save session title", "error", saveErr)
		}
		return
	}

	// Clean up title.
	var title string
	title = strings.ReplaceAll(resp.Response.Content.Text(), "\n", " ")

	// Remove thinking tags if present.
	title = thinkTagRegex.ReplaceAllString(title, "")
	title = orphanThinkTagRegex.ReplaceAllString(title, "")

	title = strings.TrimSpace(title)
	title = cmp.Or(title, DefaultSessionName)

	// Calculate usage and cost.
	var openrouterCost *float64
	for _, step := range resp.Steps {
		stepCost := a.openrouterCost(step.ProviderMetadata)
		if stepCost != nil {
			newCost := *stepCost
			if openrouterCost != nil {
				newCost += *openrouterCost
			}
			openrouterCost = &newCost
		}
	}

	modelConfig := model.CatwalkCfg
	cost := modelConfig.CostPer1MInCached/1e6*float64(resp.TotalUsage.CacheCreationTokens) +
		modelConfig.CostPer1MOutCached/1e6*float64(resp.TotalUsage.CacheReadTokens) +
		modelConfig.CostPer1MIn/1e6*float64(resp.TotalUsage.InputTokens) +
		modelConfig.CostPer1MOut/1e6*float64(resp.TotalUsage.OutputTokens)

	// Use override cost if available (e.g., from OpenRouter).
	if openrouterCost != nil {
		cost = *openrouterCost
	}

	// Skip cost accumulation
	if model.FlatRate {
		cost = 0
	}

	promptTokens := resp.TotalUsage.InputTokens + resp.TotalUsage.CacheCreationTokens
	completionTokens := resp.TotalUsage.OutputTokens

	// Atomically update only title and usage fields to avoid overriding other
	// concurrent session updates.
	saveErr := a.sessions.UpdateTitleAndUsage(ctx, sessionID, title, promptTokens, completionTokens, cost)
	if saveErr != nil {
		slog.Error("Failed to save session title and usage", "error", saveErr)
		return
	}
}

func (a *sessionAgent) openrouterCost(metadata fantasy.ProviderMetadata) *float64 {
	openrouterMetadata, ok := metadata[openrouter.Name]
	if !ok {
		return nil
	}

	opts, ok := openrouterMetadata.(*openrouter.ProviderMetadata)
	if !ok {
		return nil
	}
	return &opts.Usage.Cost
}

func (a *sessionAgent) updateSessionUsage(model Model, session *session.Session, usage fantasy.Usage, overrideCost *float64) {
	// Guard against zero usage overwriting valid token counts (e.g. network
	// disconnect where provider returns no usage). This prevents context
	// display from dropping to 0% after a transient network error.
	if usage.InputTokens == 0 && usage.OutputTokens == 0 && usage.CacheReadTokens == 0 && usage.CacheCreationTokens == 0 && (overrideCost == nil || *overrideCost == 0) {
		return
	}

	modelConfig := model.CatwalkCfg
	cost := modelConfig.CostPer1MInCached/1e6*float64(usage.CacheCreationTokens) +
		modelConfig.CostPer1MOutCached/1e6*float64(usage.CacheReadTokens) +
		modelConfig.CostPer1MIn/1e6*float64(usage.InputTokens) +
		modelConfig.CostPer1MOut/1e6*float64(usage.OutputTokens)

	a.eventTokensUsed(session.ID, model, usage, cost)

	// Use override cost if available (e.g., from OpenRouter).
	if overrideCost != nil {
		cost = *overrideCost
	}

	// Skip cost accumulation
	if model.FlatRate {
		cost = 0
	}

	session.Cost += cost
	session.CompletionTokens = usage.OutputTokens
	session.PromptTokens = usage.InputTokens + usage.CacheReadTokens
}

// setCurrentActivity updates the current activity string and publishes
// an activity notification so downstream consumers (e.g. Telegram mirror)
// can show what the agent is doing right now.
// setCurrentActivity updates the current activity string for a session and
// publishes an activity notification so downstream consumers (e.g. Telegram
// mirror) can show what the agent is doing right now.
func (a *sessionAgent) setCurrentActivity(sessionID, activity string) {
	if sessionID == "" {
		return
	}
	if prev, ok := a.currentActivity.Get(sessionID); ok && prev == activity {
		return
	}
	a.currentActivity.Set(sessionID, activity)
	if a.notify != nil {
		a.notify.Publish(pubsub.UpdatedEvent, notify.Notification{
			SessionID: sessionID,
			Type:      notify.TypeActivityUpdate,
			Activity:  activity,
		})
	}
}

func (a *sessionAgent) Cancel(sessionID string) {
	// Cancel regular requests. Don't use Take() here - we need the entry to
	// remain in activeRequests so IsBusy() returns true until the goroutine
	// fully completes (including error handling that may access the DB).
	// The defer in processRequest will clean up the entry.
	if cancel, ok := a.activeRequests.Get(sessionID); ok && cancel != nil {
		slog.Debug("Request cancellation initiated", "session_id", sessionID)
		cancel()
	}

	// Also check for summarize requests.
	if cancel, ok := a.activeRequests.Get(sessionID + "-summarize"); ok && cancel != nil {
		slog.Debug("Summarize cancellation initiated", "session_id", sessionID)
		cancel()
	}

	if a.QueuedPrompts(sessionID) > 0 {
		slog.Debug("Clearing queued prompts", "session_id", sessionID)
		a.messageQueue.Del(sessionID)
	}
}

func (a *sessionAgent) ClearQueue(sessionID string) {
	if a.QueuedPrompts(sessionID) > 0 {
		slog.Debug("Clearing queued prompts", "session_id", sessionID)
		a.messageQueue.Del(sessionID)
	}
}

// EnqueuePrompt adds a prompt to the session's message queue.
// The prompt will be processed on the next Run() cycle for this session.
func (a *sessionAgent) EnqueuePrompt(sessionID, prompt string) {
	existing, ok := a.messageQueue.Get(sessionID)
	if !ok {
		existing = []SessionAgentCall{}
	}
	existing = append(existing, SessionAgentCall{Prompt: prompt, NonInteractive: true})
	a.messageQueue.Set(sessionID, existing)
	slog.Debug("Enqueued prompt for background completion", "session_id", sessionID)
}

func (a *sessionAgent) SetAnswerShort(enabled bool) {
	a.answerShort.Set(enabled)
}

func (a *sessionAgent) AnswerShort() bool {
	return a.answerShort.Get()
}

func (a *sessionAgent) SetAnswerShortPrompt(prompt string) {
	a.answerShortPrompt.Set(prompt)
}

func (a *sessionAgent) AnswerShortPrompt() string {
	return a.answerShortPrompt.Get()
}

// SetAutonomousMode toggles autonomous auto-continuation for this agent.
func (a *sessionAgent) SetAutonomousMode(enabled bool) {
	a.autonomous.Set(enabled)
}

// SetAutoCompactTokens sets the auto-compact threshold for a single
// session. A positive value compacts at an exact token count; zero
// disables custom compaction for the session (context-window default).
func (a *sessionAgent) SetAutoCompactTokens(sessionID string, tokens int64) {
	if tokens > 0 {
		a.autoCompactTokens.Set(sessionID, tokens)
		return
	}
	a.autoCompactTokens.Del(sessionID)
}

// AutoCompactTokens returns the custom auto-compact threshold for a
// session, or zero when disabled (default context-window behavior).
func (a *sessionAgent) AutoCompactTokens(sessionID string) int64 {
	v, _ := a.autoCompactTokens.Get(sessionID)
	return v
}

func (a *sessionAgent) CancelAll() {
	if !a.IsBusy() {
		return
	}
	for key := range a.activeRequests.Seq2() {
		a.Cancel(key) // key is sessionID
	}

	timeout := time.After(5 * time.Second)
	for a.IsBusy() {
		select {
		case <-timeout:
			return
		default:
			time.Sleep(200 * time.Millisecond)
		}
	}
}

func (a *sessionAgent) IsBusy() bool {
	var busy bool
	for cancelFunc := range a.activeRequests.Seq() {
		if cancelFunc != nil {
			busy = true
			break
		}
	}
	return busy
}

func (a *sessionAgent) IsSessionBusy(sessionID string) bool {
	_, busy := a.activeRequests.Get(sessionID)
	return busy
}

func (a *sessionAgent) QueuedPrompts(sessionID string) int {
	l, ok := a.messageQueue.Get(sessionID)
	if !ok {
		return 0
	}
	return len(l)
}

func (a *sessionAgent) QueuedPromptsList(sessionID string) []string {
	l, ok := a.messageQueue.Get(sessionID)
	if !ok {
		return nil
	}
	prompts := make([]string, len(l))
	for i, call := range l {
		prompts[i] = call.Prompt
	}
	return prompts
}

func (a *sessionAgent) SetModels(large Model, small Model) {
	a.largeModel.Set(large)
	a.smallModel.Set(small)
}

func (a *sessionAgent) SetTools(tools []fantasy.AgentTool) {
	a.tools.SetSlice(tools)
}

func (a *sessionAgent) SetSystemPrompt(systemPrompt string) {
	a.systemPrompt.Set(systemPrompt)
}

func (a *sessionAgent) Model() Model {
	return a.largeModel.Get()
}

// convertToToolResult converts a fantasy tool result to a message tool result.
func (a *sessionAgent) convertToToolResult(result fantasy.ToolResultContent) message.ToolResult {
	baseResult := message.ToolResult{
		ToolCallID: result.ToolCallID,
		Name:       result.ToolName,
		Metadata:   result.ClientMetadata,
	}

	switch result.Result.GetType() {
	case fantasy.ToolResultContentTypeText:
		if r, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentText](result.Result); ok {
			baseResult.Content = r.Text
		}
	case fantasy.ToolResultContentTypeError:
		if r, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentError](result.Result); ok {
			baseResult.Content = r.Error.Error()
			baseResult.IsError = true
		}
	case fantasy.ToolResultContentTypeMedia:
		if r, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentMedia](result.Result); ok {
			if !stringext.IsValidBase64(r.Data) {
				slog.Warn("Tool returned media with invalid base64 data, discarding image",
					"tool", result.ToolName,
					"tool_call_id", result.ToolCallID,
				)
				baseResult.Content = "Tool returned image data with invalid encoding"
				baseResult.IsError = true
			} else {
				content := r.Text
				if content == "" {
					content = fmt.Sprintf("Loaded %s content", r.MediaType)
				}
				baseResult.Content = content
				baseResult.Data = r.Data
				baseResult.MIMEType = r.MediaType
			}
		}
	}

	return baseResult
}

// workaroundProviderMediaLimitations converts media content in tool results to
// user messages for providers that don't natively support images in tool results.
//
// Problem: OpenAI, Google, OpenRouter, and other OpenAI-compatible providers
// don't support sending images/media in tool result messages - they only accept
// text in tool results. However, they DO support images in user messages.
//
// If we send media in tool results to these providers, the API returns an error.
//
// Solution: For these providers, we:
//  1. Replace the media in the tool result with a text placeholder
//  2. Inject a user message immediately after with the image as a file attachment
//  3. This maintains the tool execution flow while working around API limitations
//
// Anthropic and Bedrock support images natively in tool results, so we skip
// this workaround for them.
//
// Example transformation:
//
//	BEFORE: [tool result: image data]
//	AFTER:  [tool result: "Image loaded - see attached"], [user: image attachment]
func (a *sessionAgent) workaroundProviderMediaLimitations(messages []fantasy.Message, largeModel Model) []fantasy.Message {
	providerSupportsMedia := largeModel.ModelCfg.Provider == string(catwalk.InferenceProviderAnthropic) ||
		largeModel.ModelCfg.Provider == string(catwalk.InferenceProviderBedrock)

	if providerSupportsMedia {
		return messages
	}

	convertedMessages := make([]fantasy.Message, 0, len(messages))

	for _, msg := range messages {
		if msg.Role != fantasy.MessageRoleTool {
			convertedMessages = append(convertedMessages, msg)
			continue
		}

		textParts := make([]fantasy.MessagePart, 0, len(msg.Content))
		var mediaFiles []fantasy.FilePart

		for _, part := range msg.Content {
			toolResult, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](part)
			if !ok {
				textParts = append(textParts, part)
				continue
			}

			if media, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentMedia](toolResult.Output); ok {
				decoded, err := base64.StdEncoding.DecodeString(media.Data)
				if err != nil {
					slog.Warn("Failed to decode media data", "error", err)
					textParts = append(textParts, part)
					continue
				}

				mediaFiles = append(mediaFiles, fantasy.FilePart{
					Data:      decoded,
					MediaType: media.MediaType,
					Filename:  fmt.Sprintf("tool-result-%s", toolResult.ToolCallID),
				})

				textParts = append(textParts, fantasy.ToolResultPart{
					ToolCallID: toolResult.ToolCallID,
					Output: fantasy.ToolResultOutputContentText{
						Text: "[Image/media content loaded - see attached file]",
					},
					ProviderOptions: toolResult.ProviderOptions,
				})
			} else {
				textParts = append(textParts, part)
			}
		}

		convertedMessages = append(convertedMessages, fantasy.Message{
			Role:    fantasy.MessageRoleTool,
			Content: textParts,
		})

		if len(mediaFiles) > 0 {
			convertedMessages = append(convertedMessages, fantasy.NewUserMessage(
				"Here is the media content from the tool result:",
				mediaFiles...,
			))
		}
	}

	return convertedMessages
}

// buildSummaryPrompt constructs the prompt text for session summarization.
func buildSummaryPrompt(todos []session.Todo) string {
	var sb strings.Builder
	sb.WriteString("Provide a detailed summary of our conversation above.")
	if len(todos) > 0 {
		sb.WriteString("\n\n## Current Todo List\n\n")
		for _, t := range todos {
			fmt.Fprintf(&sb, "- [%s] %s\n", t.Status, t.Content)
		}
		sb.WriteString("\nInclude these tasks and their statuses in your summary. ")
		sb.WriteString("Instruct the resuming assistant to use the `todos` tool to continue tracking progress on these tasks.")
	}
	return sb.String()
}

func providerRetryLogFields(err *fantasy.ProviderError, delay time.Duration) []any {
	fields := []any{
		"retry_delay", delay.String(),
	}
	if err == nil {
		return fields
	}
	fields = append(fields, "status_code", err.StatusCode)
	if err.Title != "" {
		fields = append(fields, "title", err.Title)
	}
	if err.Message != "" {
		fields = append(fields, "message", err.Message)
	}
	return fields
}
