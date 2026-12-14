package web

import (
	"testing"

	"github.com/abbayosua/skynet/internal/message"
	"github.com/stretchr/testify/require"
)

func TestMessageInfoMarkdown(t *testing.T) {
	t.Parallel()

	info := messageInfoFrom(message.Message{
		ID:   "msg-1",
		Role: message.Assistant,
		Parts: []message.ContentPart{message.TextContent{Text: "**bold** <script>alert(1)</script>\n" +
			"[bad](javascript:alert(1)) [good](https://example.com)\n\n" +
			"| a | b |\n|---|---|\n| 1 | 2 |\n"}},
	})

	require.Len(t, info.Parts, 1)
	part := info.Parts[0]
	require.Equal(t, "text", part.Type)
	require.Contains(t, part.Text, "**bold**")
	require.Contains(t, part.HTML, "<strong>bold</strong>")
	require.Contains(t, part.HTML, "<table>")
	require.Contains(t, part.HTML, `href="https://example.com"`)
	require.NotContains(t, part.HTML, "<script>")
	require.NotContains(t, part.HTML, "javascript:")
}

func TestTruncateTextKeepsRuneBoundary(t *testing.T) {
	t.Parallel()

	text, truncated := truncateText("ééé", 3)
	require.True(t, truncated)
	require.Equal(t, "é", text)
}
