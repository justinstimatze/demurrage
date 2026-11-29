# How select works

`demurrage select` switches wrapped hooks off and on without editing any settings file. This page explains the mechanism and its limits. The README covers the commands.

## The gate

Every wrapped hook runs through `demurrage run`, in the form the README's install section gives. Before `run` starts the hook, it reads the event, session and working directory from the hook's stdin and asks the gate whether the hook is off. A hook that is off exits 0 with no output, and its log line carries `skipped` and the rule that decided. Claude Code treats that as a hook that ran and had nothing to say.

Rule files are read on every run, so a change takes effect on the hook's next run, with no restart and no daemon. Settings files are never rewritten to switch a hook.

## Rules and layers

A rule has a `match`, an `action` (`off` or `on`), and optionally an `until` time, a `reason`, and `exact` for a project rule. The match is a hook id or a glob on the hook's name, with or without its event: `slow_hook.py*` and `Stop | slow_hook.py*` both work. A hook id is the first 8 hex characters of a SHA-1 of the event and the command.

Rules live in JSON files under `~/.local/state/demurrage/select/`, in three layers:

| Layer | File | Applies to |
| --- | --- | --- |
| Global | `global.json` | every session |
| Project | `projects/<hash of the directory>.json` | sessions in that directory and every directory under it, or only that directory for an `exact` rule |
| Session | `sessions/<session id>.json` | one session |

The gate applies the global layer, then each project layer from the root down to the session's directory, then the session layer. The last rule that matches wins. Session rules therefore override project rules, and among project rules the deepest directory decides. A rule whose `until` has passed is ignored.

## Protection and failure

The gate never disables a hook because something went wrong:

- A rule file that can't be read is skipped, and the run's log line carries `state_err`.
- A rule whose `until` isn't an RFC 3339 time is ignored, with `state_err`.
- If `~/.config/demurrage/select.json` can't be read, every hook runs, since the gate can't tell which hooks are protected.

Hooks listed under `protected` in `select.json` always run, whatever the rules say. `select off` refuses a match that reaches a protected hook. It also refuses one that reaches a `PreToolUse` or `PermissionRequest` hook, because those events can block a tool call, so switching one off by a loose glob can remove a safety check. `--force` writes the rule anyway, and the gate still runs a protected hook.

None of this stops someone who can edit the files. It stops a slip.

## What select can't reach

- A hook the wrapper doesn't cover: one in a project settings file that git tracks, and any plugin hook. Claude Code merges hooks from every settings file and has no way for a local file to remove a committed hook, so those keep running. `select list` shows them with `"wrapped": false`, and `select check` flags a rule that matches only them.
- Two hook entries that differ only by their matcher. The wrapper sees the command and not the matcher, so the two share an id and a name.
- A side agent's own runs, if its hook input doesn't carry its own `session_id`. This hasn't been tested. Before you rely on a session rule for a subagent, check its `session` in the hook log.

## Not built

- Named profiles per project, and a `select suggest` that drafts one from the hook log.
- An MCP tool that switches hooks for the calling session.
- A slash command that runs the same CLI.
