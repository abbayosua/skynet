package model

import (
	"github.com/abbayosua/skynet/internal/commands"
	"github.com/abbayosua/skynet/internal/skills"
)

// slashSkillRefs returns the skills that can be invoked as slash commands.
func (m *UI) slashSkillRefs() []commands.SkillRef {
	states := m.skillStates
	if len(states) == 0 {
		states = skills.GetLatestStates()
	}

	disabled := make(map[string]bool)
	if m.com != nil {
		if cfg := m.com.Config(); cfg != nil && cfg.Options != nil {
			for _, name := range cfg.Options.DisabledSkills {
				disabled[name] = true
			}
		}
	}

	refs := make([]commands.SkillRef, 0, len(states))
	for _, state := range states {
		if state == nil || state.State != skills.StateNormal || state.Path == "" {
			continue
		}
		if disabled[state.Name] {
			continue
		}
		refs = append(refs, commands.SkillRef{
			Name: state.Name,
			Path: state.Path,
		})
	}
	return refs
}
