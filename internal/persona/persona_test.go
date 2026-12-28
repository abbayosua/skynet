package persona

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDefaultPersonaAndRules(t *testing.T) {
	t.Parallel()
	p := DefaultPersona()
	require.Contains(t, p, "Skynet")
	require.Contains(t, p, DoneMarker)
	require.Contains(t, p, BlockedPrefix)

	r := DefaultRules()
	require.Contains(t, r, "Rules")
}

func TestEnsureAutonomousFiles(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	created, err := EnsureAutonomousFiles(dir)
	require.NoError(t, err)
	require.Len(t, created, 3)
	require.Contains(t, created, PersonaPath(dir))
	require.Contains(t, created, RulesPath(dir))
	require.Contains(t, created, RoutinesPath(dir))

	require.FileExists(t, PersonaPath(dir))
	require.FileExists(t, RulesPath(dir))
	require.FileExists(t, RoutinesPath(dir))

	// Second call must not overwrite or report created files.
	created, err = EnsureAutonomousFiles(dir)
	require.NoError(t, err)
	require.Empty(t, created)
}

func TestLoadAndWritePersona(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// Missing file falls back to the default persona.
	got, err := LoadPersona(dir)
	require.NoError(t, err)
	require.Equal(t, DefaultPersona(), got)

	// Empty file also falls back to the default persona.
	require.NoError(t, os.MkdirAll(AgentsDirName, 0o755))
	require.NoError(t, WriteFile(PersonaPath(dir), "   \n"))
	got, err = LoadPersona(dir)
	require.NoError(t, err)
	require.Equal(t, DefaultPersona(), got)

	// A written persona overrides the default.
	require.NoError(t, WritePersona(dir, "# Persona: Rina\nQA engineer."))
	got, err = LoadPersona(dir)
	require.NoError(t, err)
	require.Contains(t, got, "Rina")
	require.NotContains(t, got, "You are Skynet in **Autonomous Mode**")

	// Empty content is rejected.
	require.Error(t, WritePersona(dir, "   "))
}

func TestLoadAndWriteRules(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	rules, err := LoadRules(dir)
	require.NoError(t, err)
	require.Empty(t, rules)

	require.Error(t, AppendRule(dir, "   "))
	require.Error(t, WritePersona(dir, ""))

	require.NoError(t, AppendRule(dir, "Never deploy to production"))
	rules, err = LoadRules(dir)
	require.NoError(t, err)
	require.Equal(t, "- Never deploy to production", rules)

	require.NoError(t, AppendRule(dir, "- Always run tests"))
	rules, err = LoadRules(dir)
	require.NoError(t, err)
	require.Equal(t, "- Never deploy to production\n- Always run tests", rules)

	require.NoError(t, WriteRules(dir, "- Only one rule"))
	rules, err = LoadRules(dir)
	require.NoError(t, err)
	require.Equal(t, "- Only one rule", rules)
}

func TestBuildAutonomousPromptBlock(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, WritePersona(dir, "# Persona: Rina\nQA engineer."))
	require.NoError(t, WriteRules(dir, "- Never deploy to production."))

	block, err := BuildAutonomousPromptBlock(dir, "Jangan sentuh folder migrations.")
	require.NoError(t, err)

	require.Contains(t, block, "<autonomous_mode>")
	require.Contains(t, block, "QA engineer.")
	require.Contains(t, block, "Never deploy to production.")
	require.Contains(t, block, "<session_rules>")
	require.Contains(t, block, "Jangan sentuh folder migrations.")
	require.Contains(t, block, PersonaPath(dir))
	require.Contains(t, block, RulesPath(dir))
	require.Contains(t, block, RoutinesPath(dir))

	// Without extra rules the session_rules block is omitted.
	block, err = BuildAutonomousPromptBlock(dir, "")
	require.NoError(t, err)
	require.NotContains(t, block, "<session_rules>")

	// Without a rules file the rules block is omitted; persona falls back.
	empty := t.TempDir()
	block, err = BuildAutonomousPromptBlock(empty, "")
	require.NoError(t, err)
	require.Contains(t, block, "You are Skynet in **Autonomous Mode**")
	require.NotContains(t, block, "<rules source=")
}

func TestRoutinesPathIsUnderAgentsDir(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.True(t, strings.HasSuffix(RoutinesPath(dir), ".agents/routines.yaml"))
}
