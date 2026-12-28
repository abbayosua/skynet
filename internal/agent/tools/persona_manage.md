Read or change the persona and rules of this project. Files are stored per
folder in `.agents/persona.md` and `.agents/rules.md`, so every folder can have
its own identity.

<actions>
- `get` — show the current persona.
- `set` — replace the persona with `content`.
- `reset` — restore the default Skynet persona.
- `get_rules` — show the folder rules.
- `set_rules` — replace the rules with `content`.
- `add_rule` — append one rule (`content` is the rule text).
</actions>

<usage>
- Use this tool when the user asks to change your persona, e.g.
  "tolong ganti personamu menjadi Rina, QA engineer yang teliti" → call
  `set` with the new persona text, then confirm.
- Use `add_rule` / `set_rules` when the user gives a permanent rule for this
  folder, e.g. "jangan pernah deploy ke production" → call `add_rule`.
- Changes are applied on the next turn: the system prompt is rebuilt from
  these files on every run.
- Rules are soft instructions for the agent, not a hard sandbox.
</usage>
