package tools

import (
	"context"
	_ "embed"
	"fmt"
	"strings"

	"charm.land/fantasy"
	"github.com/abbayosua/skynet/internal/scheduler"
)

// RoutineManageToolName is the name of the routine management tool.
const RoutineManageToolName = "routine_manage"

//go:embed routine_manage.md
var routineManageDescription string

// RoutineManageParams are the inputs of the routine_manage tool.
type RoutineManageParams struct {
	Action      string `json:"action" description:"Action to perform: list, get, create, update, delete, pause, resume"`
	Name        string `json:"name,omitempty" description:"Routine name (required for get, create, update, delete, pause, resume)"`
	Description string `json:"description,omitempty" description:"Short human description of the routine"`
	Schedule    string `json:"schedule,omitempty" description:"Schedule: 5-field cron expression (e.g. \"0 9 * * 1-5\") or interval (e.g. \"30m\", \"hourly\", \"daily\")"`
	Prompt      string `json:"prompt,omitempty" description:"Prompt the agent runs when the routine fires"`
	Enabled     *bool  `json:"enabled,omitempty" description:"Whether the routine is enabled (default true)"`
	TimeoutSec  *int   `json:"timeout_seconds,omitempty" description:"Maximum run duration in seconds (0 = no timeout)"`
	Continue    *bool  `json:"continue,omitempty" description:"Keep working until DONE after the routine prompt (default false = one turn)"`
	RunOnStart  *bool  `json:"run_on_start,omitempty" description:"Run immediately when Autonomous Mode turns on (default false)"`
}

// NewRoutineManageTool creates the routine_manage tool backed by the
// per-folder .agents/routines.yaml file.
func NewRoutineManageTool(workingDir string) fantasy.AgentTool {
	return fantasy.NewAgentTool(
		RoutineManageToolName,
		routineManageDescription,
		func(ctx context.Context, params RoutineManageParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			ReportActivity(ctx, "Managing routines...")
			return handleRoutineManage(workingDir, params)
		})
}

func handleRoutineManage(workingDir string, params RoutineManageParams) (fantasy.ToolResponse, error) {
	action := strings.TrimSpace(strings.ToLower(params.Action))
	name := strings.TrimSpace(params.Name)

	switch action {
	case "list":
		routines, err := scheduler.LoadRoutines(workingDir)
		if err != nil {
			return fantasy.NewTextErrorResponse(err.Error()), nil
		}
		if len(routines) == 0 {
			return fantasy.NewTextResponse(fmt.Sprintf(
				"No routines in %s. Use action=\"create\" to add one.",
				scheduler.RoutinesPath(workingDir),
			)), nil
		}
		var sb strings.Builder
		fmt.Fprintf(&sb, "## Routines (%s)\n\n", scheduler.RoutinesPath(workingDir))
		for _, r := range routines {
			status := "enabled"
			if !r.IsEnabled() {
				status = "paused"
			}
			fmt.Fprintf(&sb, "- %s — schedule: `%s` — %s", r.Name, r.Schedule, status)
			if r.Description != "" {
				fmt.Fprintf(&sb, " — %s", r.Description)
			}
			if r.Continue {
				sb.WriteString(" — continue")
			}
			sb.WriteString("\n")
			if r.Prompt != "" {
				fmt.Fprintf(&sb, "  Prompt: %s\n", oneLine(r.Prompt))
			}
		}
		return fantasy.NewTextResponse(sb.String()), nil

	case "get":
		if name == "" {
			return fantasy.NewTextErrorResponse("name is required for action \"get\""), nil
		}
		routine, ok, err := scheduler.GetRoutine(workingDir, name)
		if err != nil {
			return fantasy.NewTextErrorResponse(err.Error()), nil
		}
		if !ok {
			return fantasy.NewTextErrorResponse(fmt.Sprintf("routine %q not found", name)), nil
		}
		return fantasy.NewTextResponse(formatRoutine(routine)), nil

	case "create":
		if name == "" {
			return fantasy.NewTextErrorResponse("name is required for action \"create\""), nil
		}
		if strings.TrimSpace(params.Schedule) == "" {
			return fantasy.NewTextErrorResponse("schedule is required for action \"create\""), nil
		}
		if strings.TrimSpace(params.Prompt) == "" {
			return fantasy.NewTextErrorResponse("prompt is required for action \"create\""), nil
		}
		routines, err := scheduler.LoadRoutines(workingDir)
		if err != nil {
			return fantasy.NewTextErrorResponse(err.Error()), nil
		}
		for _, r := range routines {
			if r.Name == name {
				return fantasy.NewTextErrorResponse(fmt.Sprintf(
					"routine %q already exists — use action \"update\" to change it", name)), nil
			}
		}
		routine := scheduler.Routine{
			Name:        name,
			Description: strings.TrimSpace(params.Description),
			Schedule:    strings.TrimSpace(params.Schedule),
			Prompt:      strings.TrimSpace(params.Prompt),
			Enabled:     params.Enabled,
			Continue:    params.Continue != nil && *params.Continue,
			RunOnStart:  params.RunOnStart != nil && *params.RunOnStart,
		}
		if params.TimeoutSec != nil {
			routine.TimeoutSec = *params.TimeoutSec
		}
		if err := scheduler.UpsertRoutine(workingDir, routine); err != nil {
			return fantasy.NewTextErrorResponse(err.Error()), nil
		}
		return fantasy.NewTextResponse(fmt.Sprintf(
			"Created routine %q in %s. It runs only while Autonomous Mode is ON.",
			name, scheduler.RoutinesPath(workingDir),
		)), nil

	case "update":
		if name == "" {
			return fantasy.NewTextErrorResponse("name is required for action \"update\""), nil
		}
		routines, err := scheduler.LoadRoutines(workingDir)
		if err != nil {
			return fantasy.NewTextErrorResponse(err.Error()), nil
		}
		idx := -1
		for i := range routines {
			if routines[i].Name == name {
				idx = i
				break
			}
		}
		if idx < 0 {
			return fantasy.NewTextErrorResponse(fmt.Sprintf("routine %q not found", name)), nil
		}
		r := routines[idx]
		if strings.TrimSpace(params.Description) != "" {
			r.Description = strings.TrimSpace(params.Description)
		}
		if strings.TrimSpace(params.Schedule) != "" {
			r.Schedule = strings.TrimSpace(params.Schedule)
		}
		if strings.TrimSpace(params.Prompt) != "" {
			r.Prompt = strings.TrimSpace(params.Prompt)
		}
		if params.Enabled != nil {
			r.Enabled = params.Enabled
		}
		if params.TimeoutSec != nil {
			r.TimeoutSec = *params.TimeoutSec
		}
		if params.Continue != nil {
			r.Continue = *params.Continue
		}
		if params.RunOnStart != nil {
			r.RunOnStart = *params.RunOnStart
		}
		routines[idx] = r
		if err := scheduler.SaveRoutines(workingDir, routines); err != nil {
			return fantasy.NewTextErrorResponse(err.Error()), nil
		}
		return fantasy.NewTextResponse(fmt.Sprintf("Updated routine %q.", name)), nil

	case "delete":
		if name == "" {
			return fantasy.NewTextErrorResponse("name is required for action \"delete\""), nil
		}
		deleted, err := scheduler.DeleteRoutine(workingDir, name)
		if err != nil {
			return fantasy.NewTextErrorResponse(err.Error()), nil
		}
		if !deleted {
			return fantasy.NewTextErrorResponse(fmt.Sprintf("routine %q not found", name)), nil
		}
		return fantasy.NewTextResponse(fmt.Sprintf("Deleted routine %q.", name)), nil

	case "pause":
		return setRoutineEnabled(workingDir, name, false)
	case "resume":
		return setRoutineEnabled(workingDir, name, true)

	default:
		return fantasy.NewTextErrorResponse(fmt.Sprintf(
			"unknown action %q. Supported actions: list, get, create, update, delete, pause, resume", params.Action,
		)), nil
	}
}

func setRoutineEnabled(workingDir, name string, enabled bool) (fantasy.ToolResponse, error) {
	if name == "" {
		return fantasy.NewTextErrorResponse("name is required"), nil
	}
	found, err := scheduler.SetRoutineEnabled(workingDir, name, enabled)
	if err != nil {
		return fantasy.NewTextErrorResponse(err.Error()), nil
	}
	if !found {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("routine %q not found", name)), nil
	}
	if enabled {
		return fantasy.NewTextResponse(fmt.Sprintf("Resumed routine %q.", name)), nil
	}
	return fantasy.NewTextResponse(fmt.Sprintf("Paused routine %q.", name)), nil
}

func formatRoutine(r scheduler.Routine) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "Name: %s\n", r.Name)
	if r.Description != "" {
		fmt.Fprintf(&sb, "Description: %s\n", r.Description)
	}
	fmt.Fprintf(&sb, "Schedule: %s\n", r.Schedule)
	fmt.Fprintf(&sb, "Enabled: %t\n", r.IsEnabled())
	fmt.Fprintf(&sb, "TimeoutSec: %d\n", r.TimeoutSec)
	fmt.Fprintf(&sb, "Continue: %t\n", r.Continue)
	fmt.Fprintf(&sb, "RunOnStart: %t\n", r.RunOnStart)
	fmt.Fprintf(&sb, "Prompt: %s\n", r.Prompt)
	return sb.String()
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
