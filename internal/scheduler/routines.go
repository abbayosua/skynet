package scheduler

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	// AgentsDirName is the per-project tracked directory for agent configuration
	// (persona, rules, routines). It is not ignored by .skynet/.gitignore.
	AgentsDirName = ".agents"
	// RoutinesFileName is the file holding every routine of a project.
	RoutinesFileName = "routines.yaml"
	// RoutineStateFileName is the runtime state file kept in the data directory.
	RoutineStateFileName = "routines-state.json"
)

const routinesHeader = `# Skynet autonomous routines.
# Each routine runs only while Autonomous Mode is ON.
# schedule accepts a 5-field cron expression (e.g. "0 9 * * 1-5") or an
# interval (e.g. "30m", "hourly", "daily").
`

const defaultRoutinesContent = routinesHeader + `routines: []
`

// Routine is one scheduled prompt of a project.
type Routine struct {
	Name        string `yaml:"name" json:"name"`
	Description string `yaml:"description,omitempty" json:"description,omitempty"`
	Schedule    string `yaml:"schedule" json:"schedule"`
	Prompt      string `yaml:"prompt" json:"prompt"`
	Enabled     *bool  `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	TimeoutSec  int    `yaml:"timeout_seconds,omitempty" json:"timeout_seconds,omitempty"`
	Continue    bool   `yaml:"continue,omitempty" json:"continue,omitempty"`
	RunOnStart  bool   `yaml:"run_on_start,omitempty" json:"run_on_start,omitempty"`
}

// IsEnabled reports whether the routine is enabled (default true).
func (r Routine) IsEnabled() bool {
	return r.Enabled == nil || *r.Enabled
}

// Validate checks the routine fields.
func (r Routine) Validate() error {
	if strings.TrimSpace(r.Name) == "" {
		return errors.New("routine name is required")
	}
	if strings.TrimSpace(r.Schedule) == "" {
		return fmt.Errorf("routine %q: schedule is required", r.Name)
	}
	if _, err := ParseSchedule(r.Schedule); err != nil {
		return fmt.Errorf("routine %q: invalid schedule %q: %w", r.Name, r.Schedule, err)
	}
	if strings.TrimSpace(r.Prompt) == "" {
		return fmt.Errorf("routine %q: prompt is required", r.Name)
	}
	if r.TimeoutSec < 0 {
		return fmt.Errorf("routine %q: timeout_seconds must be >= 0", r.Name)
	}
	return nil
}

// RoutineFile is the YAML document shape of routines.yaml.
type RoutineFile struct {
	Routines []Routine `yaml:"routines"`
}

// RoutineState is the runtime state of one routine.
type RoutineState struct {
	LastRunAt  time.Time `json:"last_run_at,omitempty"`
	LastResult string    `json:"last_result,omitempty"`
	RunCount   int       `json:"run_count,omitempty"`
}

var routineStateMu sync.Mutex

// RoutinesPath returns the path of the per-project routines file.
func RoutinesPath(workingDir string) string {
	return filepath.Join(workingDir, AgentsDirName, RoutinesFileName)
}

// RoutineStatePath returns the path of the runtime state file.
func RoutineStatePath(dataDir string) string {
	if strings.TrimSpace(dataDir) == "" {
		dataDir = filepath.Join(".", ".skynet")
	}
	return filepath.Join(dataDir, RoutineStateFileName)
}

// DefaultRoutinesContent returns the initial content of routines.yaml.
func DefaultRoutinesContent() string {
	return defaultRoutinesContent
}

// LoadRoutines reads the routines of a project. A missing file is not an
// error and returns no routines.
func LoadRoutines(workingDir string) ([]Routine, error) {
	data, err := os.ReadFile(RoutinesPath(workingDir))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if strings.TrimSpace(string(data)) == "" {
		return nil, nil
	}
	var file RoutineFile
	if err := yaml.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("parse %s: %w", RoutinesPath(workingDir), err)
	}
	return file.Routines, nil
}

// SaveRoutines validates and atomically writes all routines of a project.
func SaveRoutines(workingDir string, routines []Routine) error {
	if routines == nil {
		routines = []Routine{}
	}
	seen := make(map[string]bool, len(routines))
	for i := range routines {
		routines[i].Name = strings.TrimSpace(routines[i].Name)
		if err := routines[i].Validate(); err != nil {
			return err
		}
		if seen[routines[i].Name] {
			return fmt.Errorf("duplicate routine name %q", routines[i].Name)
		}
		seen[routines[i].Name] = true
	}
	data, err := yaml.Marshal(&RoutineFile{Routines: routines})
	if err != nil {
		return err
	}
	content := routinesHeader + string(data)
	if err := writeFileAtomic(RoutinesPath(workingDir), []byte(content), 0o644); err != nil {
		return err
	}
	return nil
}

// EnsureRoutinesFile creates routines.yaml with a template if it does not
// exist yet.
func EnsureRoutinesFile(workingDir string) (string, bool, error) {
	path := RoutinesPath(workingDir)
	if _, err := os.Stat(path); err == nil {
		return path, false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", false, err
	}
	if err := writeFileAtomic(path, []byte(defaultRoutinesContent), 0o644); err != nil {
		return "", false, err
	}
	return path, true, nil
}

// GetRoutine finds a routine by name.
func GetRoutine(workingDir, name string) (Routine, bool, error) {
	routines, err := LoadRoutines(workingDir)
	if err != nil {
		return Routine{}, false, err
	}
	name = strings.TrimSpace(name)
	for _, r := range routines {
		if r.Name == name {
			return r, true, nil
		}
	}
	return Routine{}, false, nil
}

// UpsertRoutine creates or replaces a routine by name.
func UpsertRoutine(workingDir string, routine Routine) error {
	routines, err := LoadRoutines(workingDir)
	if err != nil {
		return err
	}
	routine.Name = strings.TrimSpace(routine.Name)
	replaced := false
	for i := range routines {
		if routines[i].Name == routine.Name {
			routines[i] = routine
			replaced = true
			break
		}
	}
	if !replaced {
		routines = append(routines, routine)
	}
	return SaveRoutines(workingDir, routines)
}

// DeleteRoutine removes a routine by name.
func DeleteRoutine(workingDir, name string) (bool, error) {
	routines, err := LoadRoutines(workingDir)
	if err != nil {
		return false, err
	}
	name = strings.TrimSpace(name)
	filtered := make([]Routine, 0, len(routines))
	found := false
	for _, r := range routines {
		if r.Name == name {
			found = true
			continue
		}
		filtered = append(filtered, r)
	}
	if !found {
		return false, nil
	}
	return true, SaveRoutines(workingDir, filtered)
}

// SetRoutineEnabled enables or disables a routine by name.
func SetRoutineEnabled(workingDir, name string, enabled bool) (bool, error) {
	routines, err := LoadRoutines(workingDir)
	if err != nil {
		return false, err
	}
	name = strings.TrimSpace(name)
	found := false
	for i := range routines {
		if routines[i].Name == name {
			value := enabled
			routines[i].Enabled = &value
			found = true
			break
		}
	}
	if !found {
		return false, nil
	}
	return true, SaveRoutines(workingDir, routines)
}

// LoadRoutineState reads the runtime state of every routine.
func LoadRoutineState(dataDir string) (map[string]RoutineState, error) {
	path := RoutineStatePath(dataDir)
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]RoutineState{}, nil
		}
		return nil, err
	}
	if strings.TrimSpace(string(data)) == "" {
		return map[string]RoutineState{}, nil
	}
	out := map[string]RoutineState{}
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return out, nil
}

// UpdateRoutineState records the outcome of one routine run.
func UpdateRoutineState(dataDir, name string, ranAt time.Time, result string) error {
	routineStateMu.Lock()
	defer routineStateMu.Unlock()

	state, err := LoadRoutineState(dataDir)
	if err != nil {
		return err
	}
	entry := state[name]
	entry.LastRunAt = ranAt
	entry.LastResult = result
	entry.RunCount++
	state[name] = entry
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(RoutineStatePath(dataDir), data, 0o644)
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}
