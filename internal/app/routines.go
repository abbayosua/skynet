package app

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"charm.land/fantasy"
	"github.com/abbayosua/skynet/internal/agent"
	"github.com/abbayosua/skynet/internal/message"
	"github.com/abbayosua/skynet/internal/scheduler"
)

// routineAgent is the subset of agent.Coordinator used by RoutineRunner.
type routineAgent interface {
	Run(ctx context.Context, sessionID, prompt string, attachments ...message.Attachment) (*fantasy.AgentResult, error)
	AutonomousMode() bool
	AutonomousSessionID() string
}

const routineTickInterval = 2 * time.Second

type routineEntry struct {
	routine scheduler.Routine
	next    time.Time
}

// RoutineRunner watches the per-folder .agents/routines.yaml file and fires
// routines while Autonomous Mode is on. The file is re-read on every tick, so
// edits, additions, pauses and removals apply live without a restart.
type RoutineRunner struct {
	agentFn    func() routineAgent
	workingDir string
	dataDir    string

	mu        sync.Mutex
	entries   map[string]*routineEntry
	running   map[string]bool
	lastError string

	runCtx    context.Context
	cancel    context.CancelFunc
	startOnce sync.Once
	wg        sync.WaitGroup
}

// NewRoutineRunner creates a runner for a project. agentFn is called on every
// tick so the runner follows a coordinator that is initialized later.
func NewRoutineRunner(agentFn func() routineAgent, workingDir, dataDir string) *RoutineRunner {
	return &RoutineRunner{
		agentFn:    agentFn,
		workingDir: workingDir,
		dataDir:    dataDir,
		entries:    map[string]*routineEntry{},
		running:    map[string]bool{},
		runCtx:     context.Background(),
	}
}

// Start begins polling the routines file until ctx is canceled or Stop is
// called.
func (r *RoutineRunner) Start(ctx context.Context) {
	r.startOnce.Do(func() {
		runCtx, cancel := context.WithCancel(ctx)
		r.runCtx = runCtx
		r.cancel = cancel
		r.wg.Add(1)
		go func() {
			defer r.wg.Done()
			ticker := time.NewTicker(routineTickInterval)
			defer ticker.Stop()
			r.Tick(time.Now())
			for {
				select {
				case <-runCtx.Done():
					return
				case now := <-ticker.C:
					r.Tick(now)
				}
			}
		}()
	})
}

// Stop stops the runner and waits for the polling goroutine to exit.
func (r *RoutineRunner) Stop() {
	if r.cancel != nil {
		r.cancel()
	}
	r.wg.Wait()
}

// Tick evaluates the routines at the given time and starts the ones that are
// due. It is safe to call manually from tests.
func (r *RoutineRunner) Tick(now time.Time) {
	ag := r.agentFn()
	if ag == nil {
		return
	}
	if !ag.AutonomousMode() {
		r.mu.Lock()
		r.entries = map[string]*routineEntry{}
		r.mu.Unlock()
		return
	}
	sessionID := ag.AutonomousSessionID()
	if sessionID == "" {
		return
	}
	routines, err := scheduler.LoadRoutines(r.workingDir)
	if err != nil {
		r.mu.Lock()
		if r.lastError != err.Error() {
			r.lastError = err.Error()
			slog.Error("Failed to load routines", "path", scheduler.RoutinesPath(r.workingDir), "error", err)
		}
		r.mu.Unlock()
		return
	}

	r.mu.Lock()
	if r.entries == nil {
		r.entries = map[string]*routineEntry{}
	}
	if r.running == nil {
		r.running = map[string]bool{}
	}
	r.lastError = ""
	seen := map[string]bool{}
	var due []scheduler.Routine
	for _, routine := range routines {
		if !routine.IsEnabled() {
			delete(r.entries, routine.Name)
			continue
		}
		sched, err := scheduler.ParseSchedule(routine.Schedule)
		if err != nil {
			slog.Warn("Invalid routine schedule", "routine", routine.Name, "schedule", routine.Schedule, "error", err)
			continue
		}
		seen[routine.Name] = true
		entry, ok := r.entries[routine.Name]
		if !ok || entry.routine.Schedule != routine.Schedule {
			next := sched.Next(now)
			if routine.RunOnStart {
				next = now
			}
			if next.IsZero() {
				slog.Warn("Routine schedule has no upcoming run", "routine", routine.Name, "schedule", routine.Schedule)
			}
			entry = &routineEntry{routine: routine, next: next}
			r.entries[routine.Name] = entry
		} else {
			entry.routine = routine
		}
		if !entry.next.IsZero() && !now.Before(entry.next) && !r.running[routine.Name] {
			r.running[routine.Name] = true
			due = append(due, routine)
			entry.next = sched.Next(now)
		}
	}
	for name := range r.entries {
		if !seen[name] {
			delete(r.entries, name)
		}
	}
	r.mu.Unlock()

	for _, routine := range due {
		go r.run(ag, sessionID, routine)
	}
}

func (r *RoutineRunner) run(ag routineAgent, sessionID string, routine scheduler.Routine) {
	defer func() {
		r.mu.Lock()
		delete(r.running, routine.Name)
		r.mu.Unlock()
	}()

	baseCtx := r.runCtx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	runCtx := baseCtx
	var cancel context.CancelFunc
	if routine.TimeoutSec > 0 {
		runCtx, cancel = context.WithTimeout(baseCtx, time.Duration(routine.TimeoutSec)*time.Second)
		defer cancel()
	}
	if !routine.Continue {
		runCtx = agent.WithDisableAutoContinue(runCtx)
	}

	start := time.Now()
	slog.Info("Routine started", "routine", routine.Name, "session_id", sessionID, "schedule", routine.Schedule)
	_, err := ag.Run(runCtx, sessionID, routine.Prompt)
	result := "ok"
	if err != nil {
		if errors.Is(err, context.Canceled) || baseCtx.Err() != nil {
			result = "cancelled"
		} else {
			result = "error: " + err.Error()
		}
		slog.Warn("Routine failed", "routine", routine.Name, "error", err)
	}
	if stateErr := scheduler.UpdateRoutineState(r.dataDir, routine.Name, start, result); stateErr != nil {
		slog.Error("Failed to save routine state", "routine", routine.Name, "error", stateErr)
	}
	slog.Info("Routine finished", "routine", routine.Name, "result", result)
}
