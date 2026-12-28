package tools

import (
	"testing"

	"github.com/abbayosua/skynet/internal/scheduler"
	"github.com/stretchr/testify/require"
)

func TestRoutineManageListEmpty(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	resp, err := handleRoutineManage(dir, RoutineManageParams{Action: "list"})
	require.NoError(t, err)
	require.False(t, resp.IsError)
	require.Contains(t, resp.Content, "No routines")
}

func TestRoutineManageCRUD(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	enabled := true
	timeout := 300
	cont := true
	resp, err := handleRoutineManage(dir, RoutineManageParams{
		Action:      "create",
		Name:        "morning-check",
		Description: "Cek test pagi",
		Schedule:    "0 9 * * 1-5",
		Prompt:      "Cek semua test.",
		Enabled:     &enabled,
		TimeoutSec:  &timeout,
		Continue:    &cont,
	})
	require.NoError(t, err)
	require.False(t, resp.IsError, resp.Content)

	// Creating the same name again is rejected.
	resp, err = handleRoutineManage(dir, RoutineManageParams{
		Action: "create", Name: "morning-check", Schedule: "30m", Prompt: "x",
	})
	require.NoError(t, err)
	require.True(t, resp.IsError)
	require.Contains(t, resp.Content, "already exists")

	// Invalid schedule is rejected.
	resp, err = handleRoutineManage(dir, RoutineManageParams{
		Action: "create", Name: "bad", Schedule: "nonsense", Prompt: "x",
	})
	require.NoError(t, err)
	require.True(t, resp.IsError)
	require.Contains(t, resp.Content, "invalid schedule")

	// Second routine in the same file.
	resp, err = handleRoutineManage(dir, RoutineManageParams{
		Action: "create", Name: "lint-sweep", Schedule: "30m", Prompt: "Jalankan linter.",
	})
	require.NoError(t, err)
	require.False(t, resp.IsError, resp.Content)

	routines, err := scheduler.LoadRoutines(dir)
	require.NoError(t, err)
	require.Len(t, routines, 2)
	require.Equal(t, "morning-check", routines[0].Name)
	require.Equal(t, "lint-sweep", routines[1].Name)
	require.Equal(t, 300, routines[0].TimeoutSec)
	require.True(t, routines[0].Continue)

	// List mentions both.
	resp, err = handleRoutineManage(dir, RoutineManageParams{Action: "list"})
	require.NoError(t, err)
	require.False(t, resp.IsError)
	require.Contains(t, resp.Content, "morning-check")
	require.Contains(t, resp.Content, "lint-sweep")
	require.Contains(t, resp.Content, "enabled")
	require.Contains(t, resp.Content, "continue")

	// Get.
	resp, err = handleRoutineManage(dir, RoutineManageParams{Action: "get", Name: "morning-check"})
	require.NoError(t, err)
	require.False(t, resp.IsError)
	require.Contains(t, resp.Content, "0 9 * * 1-5")
	require.Contains(t, resp.Content, "Cek semua test.")
	require.Contains(t, resp.Content, "Cek test pagi")

	// Get missing.
	resp, err = handleRoutineManage(dir, RoutineManageParams{Action: "get", Name: "missing"})
	require.NoError(t, err)
	require.True(t, resp.IsError)
	require.Contains(t, resp.Content, "not found")

	// Update prompt and schedule.
	newSchedule := "15m"
	resp, err = handleRoutineManage(dir, RoutineManageParams{
		Action: "update", Name: "lint-sweep", Schedule: newSchedule, Prompt: "Jalankan lint dan rapikan.",
	})
	require.NoError(t, err)
	require.False(t, resp.IsError, resp.Content)
	r, ok, err := scheduler.GetRoutine(dir, "lint-sweep")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "15m", r.Schedule)
	require.Equal(t, "Jalankan lint dan rapikan.", r.Prompt)

	// Pause and resume.
	resp, err = handleRoutineManage(dir, RoutineManageParams{Action: "pause", Name: "lint-sweep"})
	require.NoError(t, err)
	require.False(t, resp.IsError, resp.Content)
	r, _, err = scheduler.GetRoutine(dir, "lint-sweep")
	require.NoError(t, err)
	require.False(t, r.IsEnabled())

	resp, err = handleRoutineManage(dir, RoutineManageParams{Action: "resume", Name: "lint-sweep"})
	require.NoError(t, err)
	require.False(t, resp.IsError, resp.Content)
	r, _, err = scheduler.GetRoutine(dir, "lint-sweep")
	require.NoError(t, err)
	require.True(t, r.IsEnabled())

	// Pause missing.
	resp, err = handleRoutineManage(dir, RoutineManageParams{Action: "pause", Name: "missing"})
	require.NoError(t, err)
	require.True(t, resp.IsError)

	// Delete.
	resp, err = handleRoutineManage(dir, RoutineManageParams{Action: "delete", Name: "morning-check"})
	require.NoError(t, err)
	require.False(t, resp.IsError, resp.Content)
	routines, err = scheduler.LoadRoutines(dir)
	require.NoError(t, err)
	require.Len(t, routines, 1)
	require.Equal(t, "lint-sweep", routines[0].Name)

	// Delete missing.
	resp, err = handleRoutineManage(dir, RoutineManageParams{Action: "delete", Name: "morning-check"})
	require.NoError(t, err)
	require.True(t, resp.IsError)

	// Unknown action.
	resp, err = handleRoutineManage(dir, RoutineManageParams{Action: "explode", Name: "lint-sweep"})
	require.NoError(t, err)
	require.True(t, resp.IsError)
	require.Contains(t, resp.Content, "unknown action")
}
