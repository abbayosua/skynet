package app

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/abbayosua/skynet/internal/message"
	"github.com/abbayosua/skynet/internal/scheduler"
	"github.com/stretchr/testify/require"
)

type fakeRoutineAgent struct {
	mu         sync.Mutex
	autonomous bool
	sessionID  string
	runs       []string
	block      chan struct{}
}

func (f *fakeRoutineAgent) Run(ctx context.Context, sessionID, prompt string, attachments ...message.Attachment) (*fantasy.AgentResult, error) {
	f.mu.Lock()
	f.runs = append(f.runs, prompt)
	block := f.block
	f.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return &fantasy.AgentResult{}, nil
}

func (f *fakeRoutineAgent) AutonomousMode() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.autonomous
}

func (f *fakeRoutineAgent) AutonomousSessionID() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sessionID
}

func (f *fakeRoutineAgent) setAutonomous(on bool) {
	f.mu.Lock()
	f.autonomous = on
	f.mu.Unlock()
}

func (f *fakeRoutineAgent) snapshotRuns() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.runs))
	copy(out, f.runs)
	return out
}

func TestRoutineRunnerOnlyRunsWhenAutonomousModeOn(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dataDir := filepath.Join(dir, ".skynet")
	require.NoError(t, scheduler.SaveRoutines(dir, []scheduler.Routine{
		{Name: "hello", Schedule: "30m", Prompt: "do it", RunOnStart: true},
	}))

	ag := &fakeRoutineAgent{sessionID: "sess-1"}
	runner := NewRoutineRunner(func() routineAgent { return ag }, dir, dataDir)
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

	// Mode off: nothing runs and nothing is scheduled.
	runner.Tick(now)
	require.Empty(t, ag.snapshotRuns())

	// Mode on: run_on_start fires immediately.
	ag.setAutonomous(true)
	runner.Tick(now)
	require.Eventually(t, func() bool {
		return len(ag.snapshotRuns()) == 1
	}, time.Second, 10*time.Millisecond)
	require.Equal(t, "do it", ag.snapshotRuns()[0])

	// State file is written after the run.
	require.Eventually(t, func() bool {
		state, err := scheduler.LoadRoutineState(dataDir)
		return err == nil && state["hello"].RunCount == 1
	}, time.Second, 10*time.Millisecond)
	state, err := scheduler.LoadRoutineState(dataDir)
	require.NoError(t, err)
	require.Equal(t, "ok", state["hello"].LastResult)
	require.False(t, state["hello"].LastRunAt.IsZero())

	// Not due again before the interval elapses.
	runner.Tick(now.Add(time.Minute))
	time.Sleep(50 * time.Millisecond)
	require.Len(t, ag.snapshotRuns(), 1)

	// Due again after 30 minutes.
	runner.Tick(now.Add(30 * time.Minute))
	require.Eventually(t, func() bool {
		return len(ag.snapshotRuns()) == 2
	}, time.Second, 10*time.Millisecond)

	// Turning mode off pauses scheduling: even far in the future nothing runs.
	ag.setAutonomous(false)
	runner.Tick(now.Add(2 * time.Hour))
	time.Sleep(50 * time.Millisecond)
	require.Len(t, ag.snapshotRuns(), 2)
}

func TestRoutineRunnerCronAndLiveEdit(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dataDir := filepath.Join(dir, ".skynet")
	require.NoError(t, scheduler.SaveRoutines(dir, []scheduler.Routine{
		{Name: "daily", Schedule: "0 9 * * *", Prompt: "daily task"},
	}))

	ag := &fakeRoutineAgent{autonomous: true, sessionID: "sess-1"}
	runner := NewRoutineRunner(func() routineAgent { return ag }, dir, dataDir)
	day := time.Date(2026, 12, 28, 8, 0, 0, 0, time.UTC)

	runner.Tick(day)
	require.Empty(t, ag.snapshotRuns())

	// Still before 09:00.
	runner.Tick(day.Add(59 * time.Minute))
	time.Sleep(50 * time.Millisecond)
	require.Empty(t, ag.snapshotRuns())

	// At 09:00 the daily routine fires.
	runner.Tick(day.Add(60 * time.Minute))
	require.Eventually(t, func() bool {
		return len(ag.snapshotRuns()) == 1
	}, time.Second, 10*time.Millisecond)
	require.Equal(t, "daily task", ag.snapshotRuns()[0])

	// Live edit: change the prompt and schedule to every 5 minutes.
	require.NoError(t, scheduler.SaveRoutines(dir, []scheduler.Routine{
		{Name: "daily", Schedule: "*/5 * * * *", Prompt: "edited task"},
	}))
	runner.Tick(day.Add(61 * time.Minute))
	time.Sleep(50 * time.Millisecond)
	require.Len(t, ag.snapshotRuns(), 1)

	runner.Tick(day.Add(65 * time.Minute))
	require.Eventually(t, func() bool {
		return len(ag.snapshotRuns()) == 2
	}, time.Second, 10*time.Millisecond)
	require.Equal(t, "edited task", ag.snapshotRuns()[1])

	// A second, disabled routine is ignored; adding a disabled routine does not run.
	require.NoError(t, scheduler.SaveRoutines(dir, []scheduler.Routine{
		{Name: "daily", Schedule: "*/5 * * * *", Prompt: "edited task"},
		{Name: "paused", Schedule: "30m", Prompt: "should not run", Enabled: boolPtr(false), RunOnStart: true},
	}))
	runner.Tick(day.Add(66 * time.Minute))
	time.Sleep(50 * time.Millisecond)
	require.Len(t, ag.snapshotRuns(), 2)

	// Removing all routines stops future runs.
	require.NoError(t, scheduler.SaveRoutines(dir, []scheduler.Routine{}))
	runner.Tick(day.Add(70 * time.Minute))
	time.Sleep(50 * time.Millisecond)
	require.Len(t, ag.snapshotRuns(), 2)
}

func TestRoutineRunnerSkipsWhilePreviousRunIsInProgress(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dataDir := filepath.Join(dir, ".skynet")
	require.NoError(t, scheduler.SaveRoutines(dir, []scheduler.Routine{
		{Name: "slow", Schedule: "30m", Prompt: "slow task", RunOnStart: true},
	}))

	ag := &fakeRoutineAgent{sessionID: "sess-1"}
	block := make(chan struct{})
	ag.block = block
	ag.setAutonomous(true)

	runner := NewRoutineRunner(func() routineAgent { return ag }, dir, dataDir)
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

	runner.Tick(now)
	require.Eventually(t, func() bool {
		return len(ag.snapshotRuns()) == 1
	}, time.Second, 10*time.Millisecond)

	// Next interval is reached while the previous run is still executing.
	runner.Tick(now.Add(30 * time.Minute))
	time.Sleep(50 * time.Millisecond)
	require.Len(t, ag.snapshotRuns(), 1)

	close(block)
	require.Eventually(t, func() bool {
		state, err := scheduler.LoadRoutineState(dataDir)
		return err == nil && state["slow"].RunCount == 1
	}, time.Second, 10*time.Millisecond)
}

func boolPtr(v bool) *bool { return &v }
