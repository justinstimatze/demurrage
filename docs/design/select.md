# Per-session hook selection

Design notes for `demurrage select`. `LAW` lines are decisions the author ruled on, and standing guesses are unbuilt. The README describes what ships.

Sessions run only the hooks relevant to their work, and a hook can be switched on or off while a session runs. Selection is a feature of `demurrage`, built on its wrapper and its log.

## Laws

Enforced: 1 of 4. An unchecked law is a sentence; nothing fails when code breaks it. A law counts as enforced only once a test or check named next to it runs and fails on a violation.

- LAW (enforced by `TestWrapperSkipsDisabledHookForOneSessionOnly`; the claim that settings files are never rewritten isn't tested): The on/off decision is made by a gate inside `demurrage run`. A disabled hook exits 0 with no output. Settings files are never rewritten per session, so a toggle takes effect on the next hook run with no restart. Gantline is optional and is used only to restart a session or show status.
- LAW (unchecked): Protected hooks are the ones you tag in a config file. The MCP tool and session-scope commands refuse to toggle a protected hook. The CLI half is tested in `TestSelectCommandsEditStateAndRefuseProtected`, and the MCP tool doesn't exist yet.
- LAW (unchecked): You choose a session's active set through named profiles per project. `demurrage select suggest` drafts a profile from the log and applies nothing. Rule-based and learned selection may come later as options, and neither is the default.
- LAW (unchecked): The feature lives inside `demurrage` as `select` subcommands over plain state files, with no daemon. It may be spun out into its own product later.

## Declined

- Gantline types the toggle commands and restarts the session as the main mechanism — chose the wrapper gate, r1.
- Protected hooks inferred from the log (anything that ever blocked) — chose user tags, r1.
- No protection for any hook — chose user tags, r1.

## Standing guesses

These came from the three cold drafts, mostly all in agreement, and have not been ruled on.

Built and tested in round 1 of the build, so they are no longer open: every hook runs unless a rule says otherwise, an unreadable state file fails open and logs `state_err`, a skipped run is logged with `skipped` and the deciding rule, state layers global then project then session with the last match winning, and rules can expire and carry a reason.

Still guesses:

- A hook's id is a short hash of its event and command. Claude Code's hook matcher isn't known to the wrapper, so two entries that differ only by matcher share an id.
- The MCP tool can toggle only the calling session and never a protected hook. It isn't built.
- A `/hooks` slash command runs the same CLI, so a human or `gantline q` can use it. It isn't built.
- Profiles per project, and `select suggest` drafting one from the log, are the chosen selection mechanism and aren't built.
- Unwrapped project and plugin hooks keep running. The docs settle that settings files merge and that a local file can't remove a committed hook, and they say an identical handler defined twice runs once. A wrapped copy in a local file has different text, so both copies would run.
- Plugin hooks can be wrapped in place, and the report flags them again after a plugin update. Not built.
- Nothing in the feature touches a git-tracked file.
- Not settled by the docs: whether a side agent's hook input carries its own `session_id`. Test it with a logging hook before relying on it.

## Rounds

| Round | Guesses flagged | Shown | Confirmed | Corrected | Killed | Author minutes |
| --- | --- | --- | --- | --- | --- | --- |
| 1 | 15 | 4 | 3 | 1 | 0 | not timed |
