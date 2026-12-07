package commands

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseSlash(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		input    string
		wantName string
		wantArgs string
		wantOK   bool
	}{
		{name: "name only", input: "/check", wantName: "check", wantOK: true},
		{name: "name and args", input: "/100x build a page", wantName: "100x", wantArgs: "build a page", wantOK: true},
		{name: "leading spaces", input: "  /review-commit now  ", wantName: "review-commit", wantArgs: "now", wantOK: true},
		{name: "no slash", input: "check", wantOK: false},
		{name: "empty slash", input: "/", wantOK: false},
		{name: "slash with spaces", input: "/   ", wantOK: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			name, args, ok := ParseSlash(tt.input)
			require.Equal(t, tt.wantOK, ok)
			require.Equal(t, tt.wantName, name)
			require.Equal(t, tt.wantArgs, args)
		})
	}
}

func TestResolveSlash_CustomCommand(t *testing.T) {
	t.Parallel()

	custom := []CustomCommand{
		{ID: "user:check", Name: "user:check", Content: "check this project"},
		{ID: "project:review", Name: "project:review", Content: "review it"},
	}

	got, ok := ResolveSlash("/check", custom, nil)
	require.True(t, ok)
	require.Equal(t, SlashCustom, got.Kind)
	require.Equal(t, "check this project", got.Content)

	got, ok = ResolveSlash("/review", custom, nil)
	require.True(t, ok)
	require.Equal(t, "review it", got.Content)
}

func TestResolveSlash_CustomCommandNestedID(t *testing.T) {
	t.Parallel()

	custom := []CustomCommand{
		{ID: "project:go:test", Name: "project:go:test", Content: "run tests"},
	}

	got, ok := ResolveSlash("/test", custom, nil)
	require.True(t, ok)
	require.Equal(t, "run tests", got.Content)
}

func TestResolveSlash_LastCommandWins(t *testing.T) {
	t.Parallel()

	custom := []CustomCommand{
		{ID: "user:check", Name: "user:check", Content: "user version"},
		{ID: "project:check", Name: "project:check", Content: "project version"},
	}

	got, ok := ResolveSlash("/check", custom, nil)
	require.True(t, ok)
	require.Equal(t, "project version", got.Content)
}

func TestResolveSlash_Arguments(t *testing.T) {
	t.Parallel()

	t.Run("dollar arguments", func(t *testing.T) {
		t.Parallel()
		custom := []CustomCommand{{
			ID:      "user:explain",
			Name:    "user:explain",
			Content: "Explain $ARGUMENTS in simple terms",
		}}

		got, ok := ResolveSlash("/explain goroutines", custom, nil)
		require.True(t, ok)
		require.Equal(t, "Explain goroutines in simple terms", got.Content)
	})

	t.Run("positional arguments", func(t *testing.T) {
		t.Parallel()
		custom := []CustomCommand{{
			ID:      "user:compare",
			Name:    "user:compare",
			Content: "Compare $1 with $2",
		}}

		got, ok := ResolveSlash("/compare apples oranges", custom, nil)
		require.True(t, ok)
		require.Equal(t, "Compare apples with oranges", got.Content)
	})

	t.Run("appended when no placeholder", func(t *testing.T) {
		t.Parallel()
		custom := []CustomCommand{{
			ID:      "user:check",
			Name:    "user:check",
			Content: "check this project",
		}}

		got, ok := ResolveSlash("/check now please", custom, nil)
		require.True(t, ok)
		require.Equal(t, "check this project\n\nnow please", got.Content)
	})
}

func TestResolveSlash_Skill(t *testing.T) {
	t.Parallel()

	refs := []SkillRef{
		{Name: "100x", Path: "/home/user/.agents/skills/100x/SKILL.md"},
	}

	got, ok := ResolveSlash("/100x build a page", nil, refs)
	require.True(t, ok)
	require.Equal(t, SlashSkill, got.Kind)
	require.Equal(t, "100x", got.Name)
	require.Contains(t, got.Content, "/home/user/.agents/skills/100x/SKILL.md")
	require.Contains(t, got.Content, "build a page")
}

func TestResolveSlash_CustomBeatsSkill(t *testing.T) {
	t.Parallel()

	custom := []CustomCommand{{ID: "user:100x", Name: "user:100x", Content: "custom"}}
	refs := []SkillRef{{Name: "100x", Path: "/skills/100x/SKILL.md"}}

	got, ok := ResolveSlash("/100x", custom, refs)
	require.True(t, ok)
	require.Equal(t, SlashCustom, got.Kind)
	require.Equal(t, "custom", got.Content)
}

func TestResolveSlash_Unknown(t *testing.T) {
	t.Parallel()

	_, ok := ResolveSlash("/nope", nil, nil)
	require.False(t, ok)
}
