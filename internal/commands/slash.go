package commands

import (
	"strings"
)

// SlashKind describes what a slash command resolves to.
type SlashKind int

const (
	// SlashCustom is a user-defined (or project) markdown command.
	SlashCustom SlashKind = iota
	// SlashSkill is an Agent Skill loaded from SKILL.md.
	SlashSkill
)

// SkillRef is the minimal information needed to invoke a skill by slash
// command.
type SkillRef struct {
	Name string
	Path string
}

// SlashInvocation is the result of resolving a "/name args" prompt.
type SlashInvocation struct {
	Kind      SlashKind
	Name      string
	Content   string
	Arguments []Argument
	Args      string
}

// ParseSlash splits a "/name args" prompt into its name and argument string.
// It returns false when the input does not start with a non-empty slash name.
func ParseSlash(input string) (name, args string, ok bool) {
	input = strings.TrimSpace(input)
	if !strings.HasPrefix(input, "/") {
		return "", "", false
	}

	input = strings.TrimPrefix(input, "/")
	idx := strings.IndexAny(input, " \t\n")
	if idx == -1 {
		if input == "" {
			return "", "", false
		}
		return input, "", true
	}

	name = input[:idx]
	if name == "" {
		return "", "", false
	}
	return name, strings.TrimSpace(input[idx+1:]), true
}

// ResolveSlash resolves a slash prompt against custom commands and skills.
// Custom commands take precedence over skills with the same name. When several
// custom commands share a short name, the last one wins (project commands are
// loaded after user commands).
func ResolveSlash(input string, custom []CustomCommand, skillRefs []SkillRef) (SlashInvocation, bool) {
	name, args, ok := ParseSlash(input)
	if !ok {
		return SlashInvocation{}, false
	}

	for i := len(custom) - 1; i >= 0; i-- {
		cmd := custom[i]
		if !matchesSlashName(cmd, name) {
			continue
		}
		return SlashInvocation{
			Kind:      SlashCustom,
			Name:      cmd.Name,
			Content:   applySlashArgs(cmd.Content, args),
			Arguments: cmd.Arguments,
			Args:      args,
		}, true
	}

	for i := len(skillRefs) - 1; i >= 0; i-- {
		ref := skillRefs[i]
		if ref.Name == "" || !strings.EqualFold(ref.Name, name) {
			continue
		}
		return SlashInvocation{
			Kind:    SlashSkill,
			Name:    ref.Name,
			Content: SkillInvocation(ref.Name, ref.Path, args),
			Args:    args,
		}, true
	}

	return SlashInvocation{}, false
}

// SkillInvocation builds the prompt that tells the agent to load a skill and
// follow it. Loading is left to the agent so the skill tracker and the view
// tool keep working exactly as they do for normal skill discovery.
func SkillInvocation(name, path, args string) string {
	var b strings.Builder
	b.WriteString("The user invoked the `")
	b.WriteString(name)
	b.WriteString("` skill.\n\n")
	b.WriteString("Load it with the view tool at `")
	b.WriteString(path)
	b.WriteString("` and follow its instructions exactly before doing any other work.")
	if strings.TrimSpace(args) != "" {
		b.WriteString("\n\nArguments from the user:\n")
		b.WriteString(args)
	}
	return b.String()
}

func matchesSlashName(cmd CustomCommand, name string) bool {
	if strings.EqualFold(cmd.ID, name) || strings.EqualFold(cmd.Name, name) {
		return true
	}

	short := cmd.ID
	if _, rest, ok := strings.Cut(short, ":"); ok {
		short = rest
	}
	if strings.EqualFold(short, name) {
		return true
	}

	if idx := strings.LastIndex(short, ":"); idx >= 0 {
		return strings.EqualFold(short[idx+1:], name)
	}
	return false
}

func applySlashArgs(content, args string) string {
	if args == "" {
		content = strings.ReplaceAll(content, "${ARGUMENTS}", "")
		return strings.ReplaceAll(content, "$ARGUMENTS", "")
	}

	replaced := false
	for _, placeholder := range []string{"$ARGUMENTS", "${ARGUMENTS}"} {
		if strings.Contains(content, placeholder) {
			content = strings.ReplaceAll(content, placeholder, args)
			replaced = true
		}
	}

	fields := strings.Fields(args)
	for i := len(fields); i >= 1; i-- {
		placeholder := "$" + string(rune('0'+i))
		if i < 10 && strings.Contains(content, placeholder) {
			content = strings.ReplaceAll(content, placeholder, fields[i-1])
			replaced = true
		}
	}

	if replaced {
		return content
	}
	return strings.TrimRight(content, "\n") + "\n\n" + args
}
