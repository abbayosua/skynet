package agent

import (
	"context"
	"strings"

	"charm.land/fantasy"
	"github.com/abbayosua/skynet/internal/persona"
)

// Autonomous mode markers the model emits at the end of a reply.
const (
	// AutonomousDoneMarker signals that the current goal is complete. The
	// agent goes idle but Autonomous Mode stays on until the user turns it
	// off, so routines and chat messages keep waking it.
	AutonomousDoneMarker = persona.DoneMarker
	// AutonomousBlockedPrefix signals that the agent cannot proceed without
	// the user. It is followed by a free-form reason.
	AutonomousBlockedPrefix = persona.BlockedPrefix
	// AutonomousContinuePrompt is injected automatically after a turn finishes
	// while Autonomous Mode is on and the model did not signal completion.
	AutonomousContinuePrompt = persona.ContinuePrompt
)

type disableAutoContinueKey struct{}

// WithDisableAutoContinue returns a context that disables autonomous
// auto-continuation for the run. Routines with continue=false use it to run
// exactly one turn.
func WithDisableAutoContinue(ctx context.Context) context.Context {
	return context.WithValue(ctx, disableAutoContinueKey{}, true)
}

func autoContinueDisabled(ctx context.Context) bool {
	disabled, _ := ctx.Value(disableAutoContinueKey{}).(bool)
	return disabled
}

// shouldContinueAutonomous reports whether the model finished a turn without
// signaling completion or being blocked, so autonomous mode should keep going.
func shouldContinueAutonomous(result *fantasy.AgentResult) bool {
	if result == nil {
		return false
	}
	if result.Response.FinishReason != fantasy.FinishReasonStop {
		return false
	}
	content := result.Response.Content.Text()
	if strings.Contains(content, AutonomousDoneMarker) {
		return false
	}
	if strings.Contains(content, AutonomousBlockedPrefix) {
		return false
	}
	return true
}
