// Package persona manages the per-folder persona, rules and autonomous prompt
// files of Skynet's Autonomous Mode.
package persona

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"text/template"

	"github.com/abbayosua/skynet/internal/scheduler"
)

// Autonomous mode markers the model emits at the end of a reply.
const (
	// DoneMarker signals that the current goal is complete. The agent goes
	// idle but Autonomous Mode stays on until the user turns it off.
	DoneMarker = "<autonomous>DONE</autonomous>"
	// BlockedPrefix signals that the agent cannot proceed without the user.
	BlockedPrefix = "<autonomous>BLOCKED"
	// ContinuePrompt is injected automatically after a turn finishes while
	// Autonomous Mode is on and the model did not signal completion.
	ContinuePrompt = `Continue the work from the previous turn.
- If there is still work left for the current request, keep going until it is fully done.
- If the work is fully complete, end your reply with <autonomous>DONE</autonomous>.
- If you are blocked and need the user, end with <autonomous>BLOCKED</autonomous>: <reason>.`
)

const (
	// AgentsDirName is the tracked per-project directory holding agent files.
	AgentsDirName = ".agents"
	// PersonaFileName is the persona file inside .agents.
	PersonaFileName = "persona.md"
	// RulesFileName is the rules file inside .agents.
	RulesFileName = "rules.md"
)

//go:embed templates/persona_default.md
var defaultPersonaContent string

//go:embed templates/rules_default.md
var defaultRulesContent string

//go:embed templates/autonomous.md.tpl
var autonomousPromptTemplate string

var autonomousPromptTmpl = template.Must(template.New("autonomous").Parse(autonomousPromptTemplate))

type autonomousPromptData struct {
	Persona      string
	Rules        string
	ExtraRules   string
	PersonaPath  string
	RulesPath    string
	RoutinesPath string
}

// DefaultPersona returns the embedded default persona.
func DefaultPersona() string {
	return strings.TrimSpace(defaultPersonaContent) + "\n"
}

// DefaultRules returns the embedded default rules template.
func DefaultRules() string {
	return strings.TrimSpace(defaultRulesContent) + "\n"
}

// PersonaPath returns the persona file path for a working directory.
func PersonaPath(workingDir string) string {
	return filepath.Join(workingDir, AgentsDirName, PersonaFileName)
}

// RulesPath returns the rules file path for a working directory.
func RulesPath(workingDir string) string {
	return filepath.Join(workingDir, AgentsDirName, RulesFileName)
}

// RoutinesPath returns the routines file path for a working directory.
func RoutinesPath(workingDir string) string {
	return scheduler.RoutinesPath(workingDir)
}

// EnsureAutonomousFiles creates the default persona, rules and routines files
// if they do not exist yet. It returns the paths that were created.
func EnsureAutonomousFiles(workingDir string) ([]string, error) {
	if strings.TrimSpace(workingDir) == "" {
		return nil, errors.New("working directory is required")
	}
	var created []string
	files := []struct {
		path    string
		content string
	}{
		{path: PersonaPath(workingDir), content: DefaultPersona()},
		{path: RulesPath(workingDir), content: DefaultRules()},
	}
	for _, f := range files {
		if _, err := os.Stat(f.path); err == nil {
			continue
		} else if !errors.Is(err, os.ErrNotExist) {
			return created, err
		}
		if err := WriteFile(f.path, f.content); err != nil {
			return created, err
		}
		created = append(created, f.path)
	}
	routinesPath, routinesCreated, err := scheduler.EnsureRoutinesFile(workingDir)
	if err != nil {
		return created, err
	}
	if routinesCreated {
		created = append(created, routinesPath)
	}
	return created, nil
}

// LoadPersona reads the persona of a project, falling back to the default
// persona when the file is missing or empty.
func LoadPersona(workingDir string) (string, error) {
	data, err := os.ReadFile(PersonaPath(workingDir))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return DefaultPersona(), nil
		}
		return "", err
	}
	content := strings.TrimSpace(string(data))
	if content == "" {
		return DefaultPersona(), nil
	}
	return content + "\n", nil
}

// LoadRules reads the rules of a project. A missing or empty file returns an
// empty string.
func LoadRules(workingDir string) (string, error) {
	data, err := os.ReadFile(RulesPath(workingDir))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

// WritePersona overwrites the persona file of a project.
func WritePersona(workingDir, content string) error {
	if strings.TrimSpace(content) == "" {
		return errors.New("persona content is required")
	}
	return WriteFile(PersonaPath(workingDir), strings.TrimSpace(content)+"\n")
}

// WriteRules overwrites the rules file of a project.
func WriteRules(workingDir, content string) error {
	return WriteFile(RulesPath(workingDir), strings.TrimSpace(content)+"\n")
}

// AppendRule adds one rule line to the rules file of a project.
func AppendRule(workingDir, rule string) error {
	rule = strings.TrimSpace(rule)
	if rule == "" {
		return errors.New("rule is required")
	}
	existing, err := LoadRules(workingDir)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(rule, "- ") && !strings.HasPrefix(rule, "* ") {
		rule = "- " + rule
	}
	if existing == "" {
		return WriteRules(workingDir, rule)
	}
	return WriteRules(workingDir, existing+"\n"+rule)
}

// BuildAutonomousPromptBlock renders the autonomous-mode block appended to the
// system prompt. Persona and rules are read fresh from disk on every call so
// edits apply on the next turn.
func BuildAutonomousPromptBlock(workingDir, extraRules string) (string, error) {
	persona, err := LoadPersona(workingDir)
	if err != nil {
		return "", err
	}
	rules, err := LoadRules(workingDir)
	if err != nil {
		return "", err
	}
	data := autonomousPromptData{
		Persona:      persona,
		Rules:        rules,
		ExtraRules:   strings.TrimSpace(extraRules),
		PersonaPath:  PersonaPath(workingDir),
		RulesPath:    RulesPath(workingDir),
		RoutinesPath: scheduler.RoutinesPath(workingDir),
	}
	var buf bytes.Buffer
	if err := autonomousPromptTmpl.Execute(&buf, data); err != nil {
		return "", fmt.Errorf("render autonomous prompt: %w", err)
	}
	return buf.String(), nil
}

// WriteFile creates parent directories and writes content to path.
func WriteFile(path, content string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(content), 0o644)
}
