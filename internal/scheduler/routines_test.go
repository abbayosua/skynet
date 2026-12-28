package scheduler

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func boolPtr(v bool) *bool { return &v }

func TestRoutinesRoundTrip(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	routines, err := LoadRoutines(dir)
	require.NoError(t, err)
	require.Empty(t, routines)

	routines = []Routine{
		{
			Name:       "morning-check",
			Schedule:   "0 9 * * 1-5",
			Prompt:     "Cek semua test dan perbaiki yang gagal.",
			TimeoutSec: 600,
			Continue:   true,
			RunOnStart: true,
		},
		{
			Name:     "lint-sweep",
			Schedule: "30m",
			Prompt:   "Jalankan linter.",
			Enabled:  boolPtr(false),
		},
		{
			Name:     "hourly-sync",
			Schedule: "hourly",
			Prompt:   "Sync data.",
		},
	}
	require.NoError(t, SaveRoutines(dir, routines))

	path := RoutinesPath(dir)
	require.Equal(t, filepath.Join(dir, ".agents", "routines.yaml"), path)

	loaded, err := LoadRoutines(dir)
	require.NoError(t, err)
	require.Len(t, loaded, 3)

	require.Equal(t, "morning-check", loaded[0].Name)
	require.Equal(t, "0 9 * * 1-5", loaded[0].Schedule)
	require.True(t, loaded[0].IsEnabled())
	require.Equal(t, 600, loaded[0].TimeoutSec)
	require.True(t, loaded[0].Continue)
	require.True(t, loaded[0].RunOnStart)

	require.Equal(t, "lint-sweep", loaded[1].Name)
	require.False(t, loaded[1].IsEnabled())

	require.Equal(t, "hourly", loaded[2].Schedule)
	require.True(t, loaded[2].IsEnabled())
}

func TestSaveRoutinesValidation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	err := SaveRoutines(dir, []Routine{{Name: "", Schedule: "30m", Prompt: "x"}})
	require.Error(t, err)
	require.Contains(t, err.Error(), "name is required")

	err = SaveRoutines(dir, []Routine{{Name: "a", Schedule: "", Prompt: "x"}})
	require.Error(t, err)
	require.Contains(t, err.Error(), "schedule is required")

	err = SaveRoutines(dir, []Routine{{Name: "a", Schedule: "nonsense", Prompt: "x"}})
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid schedule")

	err = SaveRoutines(dir, []Routine{{Name: "a", Schedule: "30m", Prompt: "  "}})
	require.Error(t, err)
	require.Contains(t, err.Error(), "prompt is required")

	err = SaveRoutines(dir, []Routine{
		{Name: "a", Schedule: "30m", Prompt: "x"},
		{Name: "a", Schedule: "1h", Prompt: "y"},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "duplicate routine name")
}

func TestEnsureRoutinesFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	path, created, err := EnsureRoutinesFile(dir)
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, RoutinesPath(dir), path)

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Contains(t, string(data), "routines: []")

	routines, err := LoadRoutines(dir)
	require.NoError(t, err)
	require.Empty(t, routines)

	_, created, err = EnsureRoutinesFile(dir)
	require.NoError(t, err)
	require.False(t, created)
}

func TestRoutineMutations(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	require.NoError(t, UpsertRoutine(dir, Routine{Name: "a", Schedule: "30m", Prompt: "x"}))
	require.NoError(t, UpsertRoutine(dir, Routine{Name: "b", Schedule: "0 9 * * *", Prompt: "y"}))

	r, ok, err := GetRoutine(dir, "a")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "x", r.Prompt)

	require.NoError(t, UpsertRoutine(dir, Routine{Name: "a", Schedule: "1h", Prompt: "x2"}))
	r, ok, err = GetRoutine(dir, "a")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "1h", r.Schedule)
	require.Equal(t, "x2", r.Prompt)

	routines, err := LoadRoutines(dir)
	require.NoError(t, err)
	require.Len(t, routines, 2)

	found, err := SetRoutineEnabled(dir, "b", false)
	require.NoError(t, err)
	require.True(t, found)
	r, _, err = GetRoutine(dir, "b")
	require.NoError(t, err)
	require.False(t, r.IsEnabled())

	found, err = SetRoutineEnabled(dir, "missing", false)
	require.NoError(t, err)
	require.False(t, found)

	deleted, err := DeleteRoutine(dir, "a")
	require.NoError(t, err)
	require.True(t, deleted)
	deleted, err = DeleteRoutine(dir, "a")
	require.NoError(t, err)
	require.False(t, deleted)

	routines, err = LoadRoutines(dir)
	require.NoError(t, err)
	require.Len(t, routines, 1)
	require.Equal(t, "b", routines[0].Name)
}

func TestRoutineState(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()

	state, err := LoadRoutineState(dataDir)
	require.NoError(t, err)
	require.Empty(t, state)

	now := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	require.NoError(t, UpdateRoutineState(dataDir, "morning-check", now, "ok"))
	require.NoError(t, UpdateRoutineState(dataDir, "morning-check", now.Add(time.Hour), "error: boom"))

	state, err = LoadRoutineState(dataDir)
	require.NoError(t, err)
	require.Len(t, state, 1)
	entry := state["morning-check"]
	require.Equal(t, 2, entry.RunCount)
	require.Equal(t, "error: boom", entry.LastResult)
	require.True(t, entry.LastRunAt.Equal(now.Add(time.Hour)))

	require.FileExists(t, filepath.Join(dataDir, RoutineStateFileName))
}
