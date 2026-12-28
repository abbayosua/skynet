package tools

import (
	"context"
	_ "embed"
	"fmt"
	"strings"

	"charm.land/fantasy"
	"github.com/abbayosua/skynet/internal/persona"
)

// PersonaManageToolName is the name of the persona management tool.
const PersonaManageToolName = "persona_manage"

//go:embed persona_manage.md
var personaManageDescription string

// PersonaManageParams are the inputs of the persona_manage tool.
type PersonaManageParams struct {
	Action  string `json:"action" description:"Action to perform: get, set, reset, get_rules, set_rules, add_rule"`
	Content string `json:"content,omitempty" description:"New persona text (set), rules text (set_rules), or rule to append (add_rule)"`
}

// NewPersonaManageTool creates the persona_manage tool backed by the
// per-folder .agents/persona.md and .agents/rules.md files.
func NewPersonaManageTool(workingDir string) fantasy.AgentTool {
	return fantasy.NewAgentTool(
		PersonaManageToolName,
		personaManageDescription,
		func(ctx context.Context, params PersonaManageParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			ReportActivity(ctx, "Managing persona...")
			return handlePersonaManage(workingDir, params), nil
		})
}

func handlePersonaManage(workingDir string, params PersonaManageParams) fantasy.ToolResponse {
	action := strings.TrimSpace(strings.ToLower(params.Action))
	content := strings.TrimSpace(params.Content)

	switch action {
	case "get":
		personaText, err := persona.LoadPersona(workingDir)
		if err != nil {
			return fantasy.NewTextErrorResponse(err.Error())
		}
		return fantasy.NewTextResponse(fmt.Sprintf("Persona (%s):\n\n%s", persona.PersonaPath(workingDir), personaText))

	case "set":
		if content == "" {
			return fantasy.NewTextErrorResponse("content is required for action \"set\"")
		}
		if err := persona.WritePersona(workingDir, content); err != nil {
			return fantasy.NewTextErrorResponse(err.Error())
		}
		return fantasy.NewTextResponse(fmt.Sprintf(
			"Persona updated in %s. It applies from the next turn.", persona.PersonaPath(workingDir),
		))

	case "reset":
		if err := persona.WritePersona(workingDir, persona.DefaultPersona()); err != nil {
			return fantasy.NewTextErrorResponse(err.Error())
		}
		return fantasy.NewTextResponse(fmt.Sprintf(
			"Persona reset to the default in %s. It applies from the next turn.", persona.PersonaPath(workingDir),
		))

	case "get_rules":
		rules, err := persona.LoadRules(workingDir)
		if err != nil {
			return fantasy.NewTextErrorResponse(err.Error())
		}
		if rules == "" {
			return fantasy.NewTextResponse(fmt.Sprintf("No rules in %s.", persona.RulesPath(workingDir)))
		}
		return fantasy.NewTextResponse(fmt.Sprintf("Rules (%s):\n\n%s", persona.RulesPath(workingDir), rules))

	case "set_rules":
		if err := persona.WriteRules(workingDir, content); err != nil {
			return fantasy.NewTextErrorResponse(err.Error())
		}
		return fantasy.NewTextResponse(fmt.Sprintf(
			"Rules updated in %s. They apply from the next turn.", persona.RulesPath(workingDir),
		))

	case "add_rule":
		if content == "" {
			return fantasy.NewTextErrorResponse("content is required for action \"add_rule\"")
		}
		if err := persona.AppendRule(workingDir, content); err != nil {
			return fantasy.NewTextErrorResponse(err.Error())
		}
		return fantasy.NewTextResponse(fmt.Sprintf(
			"Rule added to %s. It applies from the next turn.", persona.RulesPath(workingDir),
		))

	default:
		return fantasy.NewTextErrorResponse(fmt.Sprintf(
			"unknown action %q. Supported actions: get, set, reset, get_rules, set_rules, add_rule", params.Action,
		))
	}
}
