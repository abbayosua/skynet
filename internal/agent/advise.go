package agent

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/abbayosua/skynet/internal/config"
	"github.com/abbayosua/skynet/internal/message"
)

const (
	advisorProviderName    = "opencode-lite"
	advisorMaxToolText     = 4000
	advisorMaxErrorText    = 2000
	advisorEarlierMarker   = "[Earlier conversation omitted]"
	advisorNoTextError     = "advisor returned no text"
	advisorBusyError       = "agent is busy - wait for the current task to finish"
	advisorBecameBusyError = "agent became busy while waiting for the advisor"
)

// Advise runs the external advisor CLI against the current session transcript
// and appends its response to the session as an assistant message.
func (c *coordinator) Advise(ctx context.Context, sessionID, question string) error {
	if c.currentAgent.IsSessionBusy(sessionID) {
		return errors.New(advisorBusyError)
	}
	if _, err := c.sessions.Get(ctx, sessionID); err != nil {
		return fmt.Errorf("get session: %w", err)
	}

	msgs, err := c.messages.List(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("list messages: %w", err)
	}

	advisorCfg := config.Advisor{}
	if c.cfg.Config().Options != nil && c.cfg.Config().Options.Advisor != nil {
		advisorCfg = *c.cfg.Config().Options.Advisor
	}

	transcript := buildAdviceTranscript(msgs, advisorCfg.MaxPrompt())
	prompt := buildAdvicePrompt(question, transcript)
	advice, err := runAdvisorCommand(ctx, c.cfg.WorkingDir(), advisorCfg, prompt)
	if err != nil {
		return err
	}

	if c.currentAgent.IsSessionBusy(sessionID) {
		return errors.New(advisorBecameBusyError)
	}

	text := "### opencode-advise\n\n" + advice
	_, err = c.messages.Create(ctx, sessionID, message.CreateMessageParams{
		Role: message.Assistant,
		Parts: []message.ContentPart{
			message.TextContent{Text: text},
			message.Finish{
				Reason: message.FinishReasonEndTurn,
				Time:   time.Now().Unix(),
			},
		},
		Provider: advisorProviderName,
		Model:    advisorProviderName,
	})
	if err != nil {
		return fmt.Errorf("save advisor response: %w", err)
	}
	return nil
}

func buildAdvicePrompt(question, transcript string) string {
	question = strings.TrimSpace(question)
	if question == "" {
		question = "Review the current session and recommend the best next step."
	}
	return fmt.Sprintf(`You are opencode-lite, an independent senior engineering advisor for Skynet.

A Skynet session is asking for your advice. Skynet is the workhorse agent that
performed the work in the transcript below. Your job is to review that work and
give clear, specific advice.

## User focus
%s

## Conversation transcript
%s

## Instructions
- Do not modify any files.
- Do not call tools. Base your answer only on the transcript.
- Be concise and concrete. Prefer short paragraphs or bullets.
- Call out risks, blind spots, and the best next step.
- If the transcript is missing information needed to advise well, say what is
  missing instead of guessing.
`, question, transcript)
}

func buildAdviceTranscript(msgs []message.Message, maxChars int) string {
	if maxChars <= 0 {
		maxChars = config.Advisor{}.MaxPrompt()
	}

	blocks := make([]string, 0, len(msgs))
	for _, msg := range msgs {
		block := buildAdviceTranscriptBlock(msg)
		if block != "" {
			blocks = append(blocks, block)
		}
	}

	joined := strings.Join(blocks, "\n\n")
	if len(joined) <= maxChars {
		return joined
	}

	for len(blocks) > 1 {
		blocks = blocks[1:]
		joined = strings.Join(blocks, "\n\n")
		if len(joined) <= maxChars {
			return advisorEarlierMarker + "\n\n" + joined
		}
	}

	if len(blocks) == 0 {
		return ""
	}

	last := blocks[0]
	if len(last) <= maxChars {
		return advisorEarlierMarker + "\n\n" + last
	}
	return advisorEarlierMarker + "\n\n" + truncateText(last, maxChars)
}

func buildAdviceTranscriptBlock(msg message.Message) string {
	var b strings.Builder

	switch msg.Role {
	case message.User:
		b.WriteString("## User\n")
	case message.Assistant:
		b.WriteString("## Assistant\n")
	case message.Tool:
		b.WriteString("## Tool result\n")
	case message.System:
		b.WriteString("## System\n")
	default:
		b.WriteString("## " + string(msg.Role) + "\n")
	}
	if msg.IsSummaryMessage {
		b.WriteString("(summary)\n")
	}

	if text := strings.TrimSpace(msg.AllText()); text != "" {
		b.WriteString(text)
		b.WriteString("\n")
	}

	for _, tc := range msg.ToolCalls() {
		b.WriteString("\nTool call: ")
		b.WriteString(tc.Name)
		b.WriteString("\n")
		if input := strings.TrimSpace(tc.Input); input != "" {
			b.WriteString(truncateText(input, advisorMaxToolText))
			b.WriteString("\n")
		}
	}
	for _, tr := range msg.ToolResults() {
		b.WriteString("\nTool result: ")
		b.WriteString(tr.Name)
		b.WriteString("\n")
		if content := strings.TrimSpace(tr.Content); content != "" {
			b.WriteString(truncateText(content, advisorMaxToolText))
			b.WriteString("\n")
		}
		if tr.IsError {
			b.WriteString("(tool error)\n")
		}
	}

	return strings.TrimSpace(b.String())
}

func runAdvisorCommand(ctx context.Context, workingDir string, advisorCfg config.Advisor, prompt string) (string, error) {
	timeout := advisorCfg.Timeout()
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	args := append(advisorCfg.ArgsOrDefault(), prompt)
	cmd := exec.CommandContext(runCtx, advisorCfg.CommandOrDefault(), args...)
	cmd.Dir = workingDir

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		return "", fmt.Errorf("advisor timed out after %s", timeout)
	}
	if err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = strings.TrimSpace(stdout.String())
		}
		if detail != "" {
			return "", fmt.Errorf("advisor command failed: %w: %s", err, truncateText(detail, advisorMaxErrorText))
		}
		return "", fmt.Errorf("advisor command failed: %w", err)
	}

	advice, err := parseAdvisorOutput(stdout.String())
	if err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail != "" {
			return "", fmt.Errorf("%w: %s", err, truncateText(detail, advisorMaxErrorText))
		}
		return "", err
	}
	return advice, nil
}

type advisorCLIEvent struct {
	Type string `json:"type"`
	Part struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"part"`
	Error struct {
		Name    string `json:"name"`
		Message string `json:"message"`
		Data    struct {
			Message string `json:"message"`
		} `json:"data"`
	} `json:"error"`
}

func parseAdvisorOutput(output string) (string, error) {
	var (
		texts     []string
		eventErrs []string
		rawLines  []string
	)

	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, "{") {
			rawLines = append(rawLines, line)
			continue
		}

		var event advisorCLIEvent
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			rawLines = append(rawLines, line)
			continue
		}

		switch event.Type {
		case "text":
			if event.Part.Type == "text" && event.Part.Text != "" {
				texts = append(texts, event.Part.Text)
			}
		case "error":
			msg := cmp.Or(event.Error.Data.Message, event.Error.Message, event.Error.Name)
			if msg == "" {
				msg = "advisor command reported an error"
			}
			eventErrs = append(eventErrs, msg)
		}
	}

	if len(eventErrs) > 0 {
		return "", errors.New(strings.Join(eventErrs, "; "))
	}

	advice := strings.TrimSpace(strings.Join(texts, "\n\n"))
	if advice != "" {
		return advice, nil
	}

	if len(rawLines) > 0 {
		return strings.TrimSpace(strings.Join(rawLines, "\n")), nil
	}
	return "", errors.New(advisorNoTextError)
}

func truncateText(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return s
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes]) + "\n...[truncated]"
}
