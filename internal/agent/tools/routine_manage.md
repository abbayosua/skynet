Manage the scheduled routines of this project. Routines live in
`.agents/routines.yaml` and run only while Autonomous Mode is ON.

<actions>
- `list` — list all routines with schedule, status and prompt preview.
- `get` — show one routine (`name` required).
- `create` — add a new routine (`name`, `schedule`, `prompt` required).
- `update` — change fields of an existing routine (`name` required; only
  provided fields are updated).
- `delete` — remove a routine (`name` required).
- `pause` / `resume` — disable or enable a routine (`name` required).
</actions>

<schedule>
`schedule` accepts:
- A 5-field cron expression: `minute hour day-of-month month day-of-week`,
  e.g. `0 9 * * 1-5` (weekdays at 09:00), `0 2 * * *` (daily at 02:00),
  `*/30 * * * *` (every 30 minutes). Day and month names are accepted.
- An interval: `30m`, `6h`, `hourly`, `daily`, `weekly` (minimum 1 minute).
</schedule>

<fields>
- `name`: unique routine name.
- `schedule`: cron expression or interval.
- `prompt`: instruction sent to the agent when the routine fires.
- `description`: optional short description.
- `enabled`: default true. Use `pause`/`resume` to toggle.
- `timeout_seconds`: optional max run duration in seconds (0 = none).
- `continue`: when true, keep working until the agent emits
  `<autonomous>DONE</autonomous>`; when false (default) the routine runs one turn.
- `run_on_start`: when true, run immediately when Autonomous Mode turns on.
</fields>

<usage>
- Changes are written atomically to `.agents/routines.yaml` and picked up live
  while Autonomous Mode is ON — no restart needed.
- State of past runs (last run time, result, run count) is stored in the data
  directory, not in the committed YAML file.
- When the user asks in natural language to add/change/remove a routine, call
  this tool with the matching action, then confirm the resulting schedule.
</usage>
