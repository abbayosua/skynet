package agent

import (
	"runtime"
	"strings"
	"testing"

	"github.com/abbayosua/skynet/internal/config"
	"github.com/abbayosua/skynet/internal/message"
	"github.com/stretchr/testify/require"
)

func TestBuildAdviceTranscript(t *testing.T) {
	msgs := []message.Message{
		{
			Role: message.User,
			Parts: []message.ContentPart{
				message.TextContent{Text: "fix the parser"},
			},
		},
		{
			Role: message.Assistant,
			Parts: []message.ContentPart{
				message.TextContent{Text: "I will inspect the file."},
				message.ToolCall{ID: "call_1", Name: "view", Input: `{"path":"parser.go"}`},
			},
		},
		{
			Role: message.Tool,
			Parts: []message.ContentPart{
				message.ToolResult{ToolCallID: "call_1", Name: "view", Content: "package parser"},
			},
		},
	}

	got := buildAdviceTranscript(msgs, 0)
	require.Contains(t, got, "fix the parser")
	require.Contains(t, got, "I will inspect the file.")
	require.Contains(t, got, "Tool call: view")
	require.Contains(t, got, "package parser")
}

func TestBuildAdviceTranscriptTruncatesOldest(t *testing.T) {
	msgs := []message.Message{
		{Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: strings.Repeat("old ", 200)}}},
		{Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: "newest question"}}},
	}

	got := buildAdviceTranscript(msgs, 100)
	require.Contains(t, got, advisorEarlierMarker)
	require.Contains(t, got, "newest question")
	require.NotContains(t, got, strings.Repeat("old ", 200))
}

func TestParseAdvisorOutput(t *testing.T) {
	out := strings.Join([]string{
		`{"type":"step_start"}`,
		`{"type":"text","part":{"type":"text","text":"first"}}`,
		`{"type":"text","part":{"type":"text","text":"second"}}`,
		`{"type":"step_finish","part":{"reason":"stop"}}`,
	}, "\n")

	got, err := parseAdvisorOutput(out)
	require.NoError(t, err)
	require.Equal(t, "first\n\nsecond", got)
}

func TestParseAdvisorOutputError(t *testing.T) {
	out := `{"type":"error","error":{"message":"provider failed"}}`

	_, err := parseAdvisorOutput(out)
	require.ErrorContains(t, err, "provider failed")
}

func TestParseAdvisorOutputRawFallback(t *testing.T) {
	got, err := parseAdvisorOutput("plain advice\n")
	require.NoError(t, err)
	require.Equal(t, "plain advice", got)
}

func TestRunAdvisorCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires sh")
	}

	cfg := config.Advisor{
		Command:        "sh",
		Args:           []string{"-c", `printf '%s\n' '{"type":"text","part":{"type":"text","text":"hello"}}'`},
		TimeoutSeconds: 5,
	}

	got, err := runAdvisorCommand(t.Context(), t.TempDir(), cfg, "prompt")
	require.NoError(t, err)
	require.Equal(t, "hello", got)
}
