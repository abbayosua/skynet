package agent

import (
	"context"
	"path/filepath"
	"testing"

	"charm.land/fantasy"
	"github.com/abbayosua/skynet/internal/config"
	"github.com/abbayosua/skynet/internal/persona"
	"github.com/stretchr/testify/require"
)

func TestCoordinatorAutonomousModePromptAndFiles(t *testing.T) {
	env := testEnv(t)
	coord := newTestCoordinator(t, env, "test-provider", config.ProviderConfig{ID: "test-provider"})
	coord.currentAgent = newMockAgent("test-provider", 4096, func(context.Context, SessionAgentCall) (*fantasy.AgentResult, error) {
		return agentResultWithText("ok"), nil
	})

	// Mode off: the plain coder prompt is used, no autonomous block.
	prompt, err := coord.buildSystemPrompt(t.Context(), "test-provider", "test-model")
	require.NoError(t, err)
	require.NotContains(t, prompt, "<autonomous_mode>")
	require.NotContains(t, prompt, "<persona source=")

	// Turning the mode on creates the per-folder files and marks the session
	// as the autonomous session.
	require.NoError(t, coord.SetAutonomous("sess-1", true))
	require.True(t, coord.AutonomousMode())
	require.Equal(t, "sess-1", coord.AutonomousSessionID())

	require.FileExists(t, filepath.Join(env.workingDir, ".agents", "persona.md"))
	require.FileExists(t, filepath.Join(env.workingDir, ".agents", "rules.md"))
	require.FileExists(t, filepath.Join(env.workingDir, ".agents", "routines.yaml"))

	prompt, err = coord.buildSystemPrompt(t.Context(), "test-provider", "test-model")
	require.NoError(t, err)
	require.Contains(t, prompt, "<autonomous_mode>")
	require.Contains(t, prompt, "You are Skynet in **Autonomous Mode**")
	require.Contains(t, prompt, "<persona source=")
	require.Contains(t, prompt, ".agents/routines.yaml")

	// Persona, rules and extra rules are read fresh on the next build.
	require.NoError(t, persona.WritePersona(env.workingDir, "# Persona: Rina\nQA engineer."))
	require.NoError(t, persona.AppendRule(env.workingDir, "Jangan deploy ke production."))
	coord.SetAutonomousExtraRules("Aturan sesi ini.")

	prompt, err = coord.buildSystemPrompt(t.Context(), "test-provider", "test-model")
	require.NoError(t, err)
	require.Contains(t, prompt, "Rina")
	require.Contains(t, prompt, "Jangan deploy ke production.")
	require.Contains(t, prompt, "<session_rules>")
	require.Contains(t, prompt, "Aturan sesi ini.")

	// Turning the mode off restores the plain coder prompt.
	require.NoError(t, coord.SetAutonomous("sess-1", false))
	require.False(t, coord.AutonomousMode())
	prompt, err = coord.buildSystemPrompt(t.Context(), "test-provider", "test-model")
	require.NoError(t, err)
	require.NotContains(t, prompt, "<autonomous_mode>")
	require.NotContains(t, prompt, "Rina")
}
