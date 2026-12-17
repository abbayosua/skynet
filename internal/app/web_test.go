package app

import (
	"context"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/abbayosua/skynet/internal/message"
	"github.com/abbayosua/skynet/internal/pubsub"
	"github.com/stretchr/testify/require"
)

func TestAppWebBackendSelectSessionPublishesTUIMessage(t *testing.T) {
	t.Parallel()

	broker := pubsub.NewBroker[tea.Msg]()
	defer broker.Shutdown()

	app := &App{events: broker}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	events := broker.Subscribe(ctx)

	(appWebBackend{app: app}).SelectSession("sess-2")

	select {
	case ev := <-events:
		require.Equal(t, SelectSessionMsg{SessionID: "sess-2"}, ev.Payload)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for session selection event")
	}
}

func TestAppWebBackendEventsUnwrapsNestedEvent(t *testing.T) {
	t.Parallel()

	broker := pubsub.NewBroker[tea.Msg]()
	defer broker.Shutdown()

	app := &App{events: broker}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	events := (appWebBackend{app: app}).Events(ctx)
	want := pubsub.Event[message.Message]{
		Type:    pubsub.CreatedEvent,
		Payload: message.Message{ID: "msg-1", SessionID: "sess-1"},
	}
	broker.Publish(pubsub.UpdatedEvent, want)

	select {
	case raw := <-events:
		got, ok := raw.(pubsub.Event[message.Message])
		require.True(t, ok, "expected unwrapped message event, got %T", raw)
		require.Equal(t, want, got)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for web event")
	}
}
