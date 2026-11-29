# What the report doesn't measure yet

Demurrage ranks hooks by context cost, wall time and CPU. This page lists what it can't tell you, in the order worth fixing, and what other tools cover.

## Model spend

A hook that calls a model spends tokens that appear in no transcript. Demurrage only flags hook binaries whose file contains a model endpoint or `claude -p`. It doesn't show how often a run calls a model.

To measure it, set `ANTHROPIC_BASE_URL` to a local proxy and put the hook's id in the URL path. The wrapper already sets `DEMURRAGE_HOOK` in each hook's environment to a hash of its command, so a proxy can read the id from there. This works only for binaries that honor `ANTHROPIC_BASE_URL`, so check each flagged one first. Hooks that call another provider, or that run `claude -p`, need a separate path. Headless sessions already appear in the transcripts with `entrypoint: sdk-cli`.

## Plugin hooks and committed project hooks

`demurrage install` wraps `~/.claude/settings.json` and the untracked project settings files, and leaves tracked ones alone. Hooks in committed project files and in plugins stay unwrapped, so the hook log has no CPU or kill counts for them and `select` can't switch them off. `demurrage hooks` lists the tracked-file hooks under `unwrapped`. Transcripts still carry their names and `durationMs`, which is what the `Stop` table reads for their `Stop` hooks.

## Unmatched injections

Some transcript records name a hook only as `command hook N`, and `N` can't be decoded from `settings.json` because plugin and project hooks are counted in it. The report matches those injections by text hash against the hook log. Rows it can't match start with `?` and show an `unnamed` code instead of the injected text. Pass `-labels` to see the first 48 characters of the text, and don't share a report made that way.

## Token counts are estimates

The size of an injection is its length divided by 4. The price side uses each reply's real `usage` block, so a row's cost is accurate in its ratios and approximate in its absolute size.

## Scan speed

Each run re-reads every transcript modified in the window, which took about four minutes for 8 to 10 GB of transcripts. Storing a byte offset per file and reading only the new lines would make a rerun cheap.

## Related tools

As of 2026-11-27, none of these attributes cost to an individual hook:

- `ccusage` reports by day, session and block.
- The official OpenTelemetry export has no hook metrics. Its beta `claude_code.hook` span covers all matching hooks together.
- Requests for per-hook telemetry were closed: OTel events for the hook lifecycle ([#44983](https://github.com/anthropics/claude-code/issues/44983)) and hook runtime telemetry ([#50287](https://github.com/anthropics/claude-code/issues/50287)) as duplicates, and hook timing in the CLI ([#30859](https://github.com/anthropics/claude-code/issues/30859)) as not planned.

## Export to an observability backend

`demurrage export` sends spans and metrics, as `docs/otel.md` describes. Three things remain.

- Spans for plugin hooks and hooks in committed project files, which depends on wrapping them.
- Linking a hook span to the turn's own span from Claude Code's telemetry. Claude Code has no per-hook data of its own, so the two traces would join on the session id.
- Splitting the dashboard's panels on `claude_code.hook.async`, so it separates time that held up a turn from time that didn't. Spans and metrics already carry the attribute.
