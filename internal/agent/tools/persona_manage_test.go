package tools

import (
	"testing"

	"github.com/abbayosua/skynet/internal/persona"
	"github.com/stretchr/testify/require"
)

func TestPersonaManage(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// Get falls back to the default persona.
	resp := handlePersonaManage(dir, PersonaManageParams{Action: "get"})
	require.False(t, resp.IsError)
	require.Contains(t, resp.Content, "You are Skynet in **Autonomous Mode**")

	// Set a custom persona.
	resp = handlePersonaManage(dir, PersonaManageParams{
		Action:  "set",
		Content: "# Persona: Rina\nQA engineer yang teliti.",
	})
	require.False(t, resp.IsError)
	require.Contains(t, resp.Content, "applies from the next turn")

	loaded, err := persona.LoadPersona(dir)
	require.NoError(t, err)
	require.Contains(t, loaded, "Rina")

	// Set with empty content errors.
	resp = handlePersonaManage(dir, PersonaManageParams{Action: "set", Content: "  "})
	require.True(t, resp.IsError)

	// Reset restores the default.
	resp = handlePersonaManage(dir, PersonaManageParams{Action: "reset"})
	require.False(t, resp.IsError)
	loaded, err = persona.LoadPersona(dir)
	require.NoError(t, err)
	require.Equal(t, persona.DefaultPersona(), loaded)

	// Rules: get empty, add, get, set, get.
	resp = handlePersonaManage(dir, PersonaManageParams{Action: "get_rules"})
	require.False(t, resp.IsError)
	require.Contains(t, resp.Content, "No rules")

	resp = handlePersonaManage(dir, PersonaManageParams{Action: "add_rule", Content: "Jangan deploy ke production."})
	require.False(t, resp.IsError)
	require.Contains(t, resp.Content, "Rule added")

	resp = handlePersonaManage(dir, PersonaManageParams{Action: "get_rules"})
	require.False(t, resp.IsError)
	require.Contains(t, resp.Content, "- Jangan deploy ke production.")

	resp = handlePersonaManage(dir, PersonaManageParams{Action: "set_rules", Content: "- Hanya satu aturan."})
	require.False(t, resp.IsError)
	rules, err := persona.LoadRules(dir)
	require.NoError(t, err)
	require.Equal(t, "- Hanya satu aturan.", rules)

	// Unknown action.
	resp = handlePersonaManage(dir, PersonaManageParams{Action: "nope"})
	require.True(t, resp.IsError)
	require.Contains(t, resp.Content, "unknown action")
}
