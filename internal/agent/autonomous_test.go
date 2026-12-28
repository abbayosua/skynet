package agent

import (
	"context"
	"errors"
	"sync"
	"testing"

	"charm.land/fantasy"
	"github.com/stretchr/testify/require"
)

// scriptedModel is a fake fantasy.LanguageModel that replays canned text
// responses, one per stream call.
type scriptedModel struct {
	mu        sync.Mutex
	responses []string
	calls     int
}

func (m *scriptedModel) next() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	idx := m.calls
	m.calls++
	if idx < len(m.responses) {
		return m.responses[idx]
	}
	return ""
}

func (m *scriptedModel) callCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls
}

func (m *scriptedModel) Generate(context.Context, fantasy.Call) (*fantasy.Response, error) {
	return nil, errors.New("not implemented")
}

func (m *scriptedModel) Stream(_ context.Context, _ fantasy.Call) (fantasy.StreamResponse, error) {
	text := m.next()
	return func(yield func(fantasy.StreamPart) bool) {
		if !yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextStart, ID: "t1"}) {
			return
		}
		if !yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextDelta, ID: "t1", Delta: text}) {
			return
		}
		if !yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextEnd, ID: "t1"}) {
			return
		}
		if !yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonStop}) {
			return
		}
	}, nil
}

func (m *scriptedModel) GenerateObject(context.Context, fantasy.ObjectCall) (*fantasy.ObjectResponse, error) {
	return nil, errors.New("not implemented")
}

func (m *scriptedModel) StreamObject(context.Context, fantasy.ObjectCall) (fantasy.ObjectStreamResponse, error) {
	return nil, errors.New("not implemented")
}

func (m *scriptedModel) Provider() string { return "test" }
func (m *scriptedModel) Model() string    { return "test-model" }

func TestSessionAgentAutonomousAutoContinueUntilDone(t *testing.T) {
	env := testEnv(t)
	model := &scriptedModel{responses: []string{
		"mulai mengerjakan",
		"masih mengerjakan",
		"selesai\n" + AutonomousDoneMarker,
	}}
	titleModel := &scriptedModel{responses: []string{"Test Title"}}
	sa := testSessionAgent(env, model, titleModel, "system prompt")
	sa.SetAutonomousMode(true)

	ctx := t.Context()
	sess, err := env.sessions.Create(ctx, "autonomous")
	require.NoError(t, err)

	result, err := sa.Run(ctx, SessionAgentCall{SessionID: sess.ID, Prompt: "kerjakan tugas"})
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, 3, model.callCount())

	msgs, err := env.messages.List(ctx, sess.ID)
	require.NoError(t, err)
	// 3 user prompts + 3 assistant replies.
	require.Len(t, msgs, 6)

	userMsgs, err := env.messages.ListUserMessages(ctx, sess.ID)
	require.NoError(t, err)
	require.Len(t, userMsgs, 3)
	require.Equal(t, "kerjakan tugas", userMsgs[0].Content().Text)
	require.Equal(t, AutonomousContinuePrompt, userMsgs[1].Content().Text)
	require.Equal(t, AutonomousContinuePrompt, userMsgs[2].Content().Text)
}

func TestSessionAgentAutonomousStopsOnBlocked(t *testing.T) {
	env := testEnv(t)
	model := &scriptedModel{responses: []string{
		AutonomousBlockedPrefix + ">: butuh API key",
		"tidak boleh dipanggil",
	}}
	titleModel := &scriptedModel{responses: []string{"Test Title"}}
	sa := testSessionAgent(env, model, titleModel, "system prompt")
	sa.SetAutonomousMode(true)

	ctx := t.Context()
	sess, err := env.sessions.Create(ctx, "autonomous")
	require.NoError(t, err)

	_, err = sa.Run(ctx, SessionAgentCall{SessionID: sess.ID, Prompt: "kerjakan tugas"})
	require.NoError(t, err)
	require.Equal(t, 1, model.callCount())
}

func TestSessionAgentAutonomousModeOffDoesNotContinue(t *testing.T) {
	env := testEnv(t)
	model := &scriptedModel{responses: []string{
		"jawaban biasa",
		"tidak boleh dipanggil",
	}}
	titleModel := &scriptedModel{responses: []string{"Test Title"}}
	sa := testSessionAgent(env, model, titleModel, "system prompt")

	ctx := t.Context()
	sess, err := env.sessions.Create(ctx, "normal")
	require.NoError(t, err)

	_, err = sa.Run(ctx, SessionAgentCall{SessionID: sess.ID, Prompt: "halo"})
	require.NoError(t, err)
	require.Equal(t, 1, model.callCount())
}

func TestSessionAgentAutonomousDisableAutoContinueContext(t *testing.T) {
	env := testEnv(t)
	model := &scriptedModel{responses: []string{
		"satu turn saja",
		"tidak boleh dipanggil",
	}}
	titleModel := &scriptedModel{responses: []string{"Test Title"}}
	sa := testSessionAgent(env, model, titleModel, "system prompt")
	sa.SetAutonomousMode(true)

	ctx := t.Context()
	sess, err := env.sessions.Create(ctx, "routine")
	require.NoError(t, err)

	_, err = sa.Run(WithDisableAutoContinue(ctx), SessionAgentCall{SessionID: sess.ID, Prompt: "routine"})
	require.NoError(t, err)
	require.Equal(t, 1, model.callCount())
}
