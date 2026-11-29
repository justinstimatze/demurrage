# demurrage

Demurrage reads Claude Code's transcripts and prints what each hook costs you: context tokens, wall-clock time and CPU. Use it to decide which hooks to trim, gate, make async or delete.

A hook's output enters the model's context and is read again on every later turn until the next compaction, when Claude Code summarises the conversation and drops the old context. A `Stop` hook that runs in the foreground, the default, adds its runtime to the end of every turn, because the turn waits for it. Neither shows up in Claude Code's own usage numbers, which don't break anything down by hook.

## Before you begin

demurrage runs on Linux and macOS. Windows is unsupported. You need Go 1.26 or later and Claude Code transcripts in `~/.claude/projects`. It was tested against Claude Code 2.1.332. The transcript format is undocumented, and a Claude Code release can change it.

Nothing leaves your machine. demurrage reads local files and writes a local log, and only `demurrage export` sends anything, to the OTLP endpoint you name.

Install the binary:

```bash
go install github.com/justinstimatze/demurrage@latest
```

This puts it in `$(go env GOPATH)/bin`, usually `~/go/bin`, which must be on your `PATH`. From a clone, `make install` does the same and stamps the version from `git describe`.

## See what your hooks cost

Run `demurrage` with the number of days of transcripts to read:

```bash
demurrage -days 1 > report.txt
```

The first table looks like this, here for a made-up session with two hooks that print text:

```
     cost   carried  injected  fires   each rewrites  hook
      26k      165k        5k     20    262        0  UserPromptSubmit | notes-hook remind
      12k       91k        1k      1   1499        0  SessionStart | session-banner.sh
```

`injected` is the tokens a hook's output put into context, rounded to thousands, and `each` is that per run, unrounded. `carried` is those tokens times the replies that read them again before compaction.

Each run reads every transcript modified in the window. With 8 to 10 GB of transcripts in that window, a run took about four minutes, a minute and a half of it CPU and the rest reading files, and used under 50 MB of memory. Write the output to a file, then read the file. The report has seven sections:

| Section | What it shows |
| --- | --- |
| Hook context cost | One row per hook: `cost`, `carried`, `injected`, `fires` and `rewrites`. |
| Side agents | The same cost table, restricted to side agents: the subagents a session starts, whose transcripts sit under `subagents/`. It gives their share of all input spend and of all hook cost. |
| Hook runs, from the hook log | Wall time, CPU, exit codes and kills per hook. Empty until you install the wrapper below. |
| Stop hooks the turn waited on | Per `Stop` hook, from `stop_hook_summary` records: turns where it ran in the foreground, with its duration, and turns where it ran async. |
| Hook latency from transcript `durationMs` | Timings Claude Code records itself. It covers plugin hooks and the days before logging, and it times only one hook per `Stop` event; the `Stop` table above fills that gap. |
| Hooks that may call a model themselves | Hook binaries that contain a model endpoint or `claude -p`. A match means the string is in the file. It doesn't show how often a run calls a model. |
| Headless sessions | Token totals for headless sessions, the ones `claude -p` and the Agent SDK run with no one at the terminal, by working directory. |

`cost` is in input-token equivalents, and one equivalent is the price of one fresh input token. A hook's tokens are estimated as its text's length divided by 4, so every figure in this table is an estimate. The first reply after a hook injects text pays the cache-write price from that reply's own `usage` block. Later replies pay 0.1. A reply that wrote more cache than it read pays the write price again, and the `rewrites` column counts those. The report also prints hooks' share of all input-side spend, so you can see whether any of this matters for your setup.

Flags:

- `-days N` sets how many days back to read, and takes a fraction such as `0.5`. The default is 7 here and 1 for `demurrage hooks`.
- `-top N` sets how many rows each table prints (default 25).
- `-log FILE` points at a different hook log.
- `-labels` names unmatched injections by the first 48 characters of their text. It is off by default because that text can be private, so don't use it on a report you share.
- `-version`, or `demurrage version`, prints the build's version.

`demurrage help` lists every subcommand, and `-h` after one prints its flags. Every command exits 0 on success, 1 on failure and 2 on a usage error. `select check` exits 1 when it finds a problem, and `run` returns the hook's own exit code.

## Log every hook run

Transcripts name a hook only as `command hook N` in some records, and they record a duration for only one `Stop` hook per turn. The wrapper fixes both: `demurrage install` puts `demurrage run` in front of each command hook in your settings, and it times and logs every run.

1. Install the binary in a stable place, as above. The wrapper calls it by absolute path. If you delete it, each wrapped hook runs as written and nothing is logged.
2. Run `demurrage install`. It prints one line per settings file with the command hooks it would wrap, and writes nothing:

   ```
   /home/you/.claude/settings.json: 3 command hooks to wrap or update
   dry run; pass --apply to write
   ```

3. Check your hook commands for secrets passed as plain arguments. The log records each command, and redaction, described below, catches only known shapes.
4. Run `demurrage install --apply`. New sessions use the wrapped hooks. To undo it at any time, run `demurrage uninstall --apply`.

What `--apply` does:

- It copies your user settings file to `settings.json.pre-demurrage`, and each project file to `~/.local/state/demurrage/backups/`, with a `.path` file beside each copy naming its original. Nothing new appears in the project.
- It rewrites each command hook as `if [ -x '<binary>' ]; then '<binary>' run --sync -- '<original command>'; else eval '<original command>'; fi`, with `--async` for a hook marked async. The `else` branch runs your hook unchanged if the binary is gone. A wrapper without that branch, as older demurrage builds wrote, gets it.
- It writes each file's keys in alphabetical order.
- It writes a symlinked settings file through to its target and keeps the file's mode. If the file changes while install runs, it writes nothing and says so.

Each run appends one line to `~/.local/state/demurrage/hooks.jsonl`: the command, event, session, tool name, wall time, CPU time, peak memory, exit code, output size, and the length and hash of any text the hook put into context. The log never holds stdin, stdout or stderr text.

Redaction of the logged command is best-effort. `<redacted>` replaces:

- each `NAME=value` value;
- the value of a flag named for a secret: `--token`, `--api-key`, `--password`, `--pw` and the like;
- `Authorization`, API-key and token header values;
- the password in `-u user:pw`, in a URL, and in MySQL's `-pSECRET`;
- URL query values named for a secret, such as `?api_key=`;
- tokens with a well-known prefix, such as `sk-ant-`, `ghp_` or `AKIA`.

A secret in any other shape, such as a bare positional argument or a JSON body, is logged as written. The same redaction applies to hook names in reports, spans and metrics.

Set `DEMURRAGE_LOG` to write it somewhere else. A line is about 280 bytes, and nothing rotates the log, so move or truncate it yourself when it grows.

Each hook runs in its own process group, and the wrapper passes `SIGTERM`, `SIGINT` and `SIGHUP` on to the whole group. A `SIGKILL` can't be passed on. On Linux the kernel then kills the hook's shell too. Processes the shell started may outlive it. On macOS the hook keeps running.

The wrapper passes stdin, stdout, stderr and the exit code through unchanged, and runs the hook under the same shell Claude Code would: `$SHELL` if it is bash, zsh or sh, otherwise bash. If that shell won't start it retries under `/bin/sh`. A crash in the wrapper itself exits 2, which Claude Code shows as a blocking error rather than quietly skipping a guard. It adds about 5 ms per hook: a median of 6.2 ms wrapped against 1.4 ms bare, measured on one Linux machine. It sets `DEMURRAGE_HOOK` in the hook's environment to a hash of the command.

Install covers `~/.claude/settings.json` and the project settings files that git doesn't track: `.claude/settings.local.json`, and a `.claude/settings.json` outside version control. It finds projects from the working directories in your last 30 days of transcripts, and checks each directory and its parents up to your home directory. A file git tracks is committed for everyone on the project, so install lists it as `tracked, left alone` and never rewrites it. `demurrage hooks` lists the hooks in those files under `unwrapped`, so you can see what the wrapper can't measure. Pass `--user-only` to touch `~/.claude/settings.json` alone, or `--settings PATH` to touch exactly one file.

A rewritten local file holds the absolute path to the `demurrage` binary. If you move or delete the binary, those hooks run unwrapped and unlogged until you run `demurrage uninstall --apply` or install again from the new location. Plugin hooks aren't in any settings file, so the wrapper doesn't cover them.

`demurrage uninstall --apply` unwraps every hook install wrapped, in the same set of files.

demurrage writes these files, and uninstall removes none of them:

| Path | What it is |
| --- | --- |
| `~/.claude/settings.json.pre-demurrage` | Your user settings as they were before the first install. |
| `~/.local/state/demurrage/backups/` | The same for each project file, with a `.path` file naming the original. |
| `~/.local/state/demurrage/hooks.jsonl` | The hook log, and `hooks.jsonl.otlp-offset` once you run `export`. |
| `~/.local/state/demurrage/select/` | The rules `select` writes. |
| `~/.config/demurrage/` | Files you create: `select.json` for protected hooks, and `export.env` for the systemd unit. |

To remove everything, run `demurrage uninstall --apply`, then delete `~/.local/state/demurrage`, `~/.config/demurrage` and the binary. Keep `settings.json.pre-demurrage` until you've checked your settings.

## Let an agent watch your hooks

`demurrage hooks` prints the hook log as JSON: one entry per hook with its runs, wall time (total, mean, p95, max), CPU, context characters, failures and kills, sorted by `held_up_ms`. It also lists `events`: how long each one made a session wait. Hooks of one event run in parallel, so an event waits for its slowest foreground hook, and an entry's `held_up_ms` is the time that hook added beyond the next slowest. `recent` is the last hour, so a fixed hook stops looking slow before the window average catches up. Each entry carries `findings` when a hook is slow in the foreground, was killed, fails often or injects a lot of context. A slow hook is reported only once it averages over 2 s and has held up its event by 60 s in all, so a fresh log may show none. The thresholds are constants at the top of `hooks.go`, and `docs/hooks-json.md` describes every field. Run `demurrage hooks -days 1` and read it yourself, or hand it to an agent.

An entry's `mode` says whether the hook is `async`. `demurrage install --apply` copies that setting from `settings.json` into the wrapper. A wrapper written by an older build doesn't record the mode, and install adds it. Until then the mode reads `unknown`, and a slow async hook is reported as a slow foreground one.

To let an agent call the report itself, run `demurrage mcp`. It is an MCP server over stdio with one read-only tool, `hook_report`, that takes `days` and `top` and returns the same JSON. Register it with `claude mcp add demurrage -- demurrage mcp`.

## Switch a hook off for one session

A wrapped hook can be switched off without editing any settings file. `demurrage run` checks a rule file before it starts the hook, and a hook that is off exits 0 with no output. The next run in that session obeys the change, with no restart.

```bash
demurrage select off 'slow_hook.py*' --session <session id> --for 1h --reason noisy
demurrage select on 'slow_hook.py*' --session <session id>
demurrage select list --session <session id>
```

A rule has a match and a scope:

- The match is a hook id, which `select list` prints, or a glob on the hook's name, where `*` matches any run of characters.
- `--session ID` limits it to one session. Inside a Claude Code session, the default is that session's id, from `CLAUDE_CODE_SESSION_ID`. Outside one, you must name a scope.
- `--project DIR` covers sessions in that directory and every directory under it, so it reaches a worktree or a subdirectory. Add `--exact` to keep it to that one directory, which you need for a folder like `~/Documents` that holds all your other projects.
- `--global` covers every session.
- `--for 1h` gives the rule an expiry.

Where rules overlap, the most specific wins: session over project over global, and the deepest project directory first. `select list` names the rule that decided each hook in `by`. `demurrage select check` flags rules that match no hook, and `select off` warns on stderr when its match reaches none.

Two guards keep a rule from switching off a safety check:

- Hooks you list under `protected` in `~/.config/demurrage/select.json` always run. The file is `{"protected": ["git-leak-guard.sh"]}`. `select off` refuses a match on one, and the gate ignores any rule that would switch one off, even a forced one. If `select.json` can't be read, the gate runs every hook.
- `select off` refuses a match on a `PreToolUse` or `PermissionRequest` hook, since those can block a tool call, unless you pass `--force`. It looks in your user settings and in the project files the rule can reach: every recent project for `--global`, which takes seconds, and the directory's own files for `--project` or `--session`. If it can't read the settings file, it refuses.

These stop a slip. They don't stop anyone who can edit the files.

If a rule file can't be read, the hook runs, and the log line carries `state_err`. A skipped run is logged with `skipped` and the rule that stopped it, and `demurrage hooks` counts it under `skipped` and leaves it out of every cost figure.

`select` reaches a hook only after `demurrage install --apply` has wrapped it, and that includes hooks in untracked project files. Claude Code merges the hooks from every settings file and can't remove one a committed project file defines, so a hook in a tracked `.claude/settings.json` or a plugin keeps running. `select list --project DIR` reads DIR's project settings too. It prints JSON with one entry per hook under `hooks`: `id`, `event`, `hook`, `state` (`on` or `off`), `by` (the rule that decided, absent when none matched), `protected`, `source` (`user`, `project-local` or `project`) and `wrapped`, which is false for a hook a rule can't reach. `select check` flags a rule whose only matches are unwrapped hooks.

## Next steps

- Send the hook log to an OpenTelemetry backend with `demurrage export`, and import the example Grafana dashboard. See `docs/otel.md`.
- Read `docs/recommendations.md` for a worked example: one day on a heavy setup, and the changes it led to.
- Read `docs/roadmap.md` for what the report doesn't measure yet.

## Licence

MIT. See `LICENSE`.
