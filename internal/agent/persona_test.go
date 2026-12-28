package agent

import (
	"context"
	"testing"

	"charm.land/fantasy"
	"github.com/stretchr/testify/require"
)

func TestShouldContinueAutonomous(t *testing.T) {
	t.Parallel()

	require.False(t, shouldContinueAutonomous(nil))

	response := func(text string, reason fantasy.FinishReason) *fantasy.AgentResult {
		return &fantasy.AgentResult{
			Response: fantasy.Response{
				Content:      fantasy.ResponseContent{fantasy.TextContent{Text: text}},
				FinishReason: reason,
			},
		}
	}

	require.True(t, shouldContinueAutonomous(response("sedang mengerjakan...", fantasy.FinishReasonStop)))
	require.False(t, shouldContinueAutonomous(response("selesai\n"+AutonomousDoneMarker, fantasy.FinishReasonStop)))
	require.False(t, shouldContinueAutonomous(response(AutonomousBlockedPrefix+">: butuh kredensial", fantasy.FinishReasonStop)))
	require.False(t, shouldContinueAutonomous(response("panggil tool", fantasy.FinishReasonToolCalls)))
	require.False(t, shouldContinueAutonomous(response("", fantasy.FinishReasonError)))
}

func TestWithDisableAutoContinue(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	require.False(t, autoContinueDisabled(ctx))
	require.True(t, autoContinueDisabled(WithDisableAutoContinue(ctx)))
}
