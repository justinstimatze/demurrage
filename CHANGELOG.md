# Changelog

## v0.1.1 (2026-11-29)

- A project settings file's backup records the path it was named from. Where that path ran through a symlink, as every temp path on macOS does, the `.path` file named the resolved file instead.

## v0.1.0 (2026-11-29)

First release. Runs on Linux and macOS; Windows is unsupported.

- `demurrage -days N` ranks every command hook by what its output costs in context, priced from each reply's own `usage` block, and reports hook latency, the `Stop` hooks each turn waited on, side-agent spend, hooks that name a model endpoint, and headless sessions.
- `demurrage install --apply` wraps the command hooks in `~/.claude/settings.json` and in untracked project settings files, so each run is logged with wall time, CPU, peak memory, exit code and context size. Files git tracks are listed and left alone. `install` without `--apply` prints what it would change, and `uninstall --apply` restores the original commands. If the binary is missing, a wrapped hook runs unchanged, so a blocking hook still blocks. The wrapper runs the hook under `$SHELL` when that is bash, zsh or sh, as Claude Code does, and retries under `/bin/sh` if that shell won't start. With no home directory it logs nothing and applies no rules. Install writes through a symlinked settings file, keeps its mode, refuses to write over a concurrent change, and keeps project files' backups out of the project.
- The hook log holds no hook input or output text. Logged commands and hook names are redacted, best-effort: `NAME=value` values, secret-named flag values, auth and token headers, URL, `-u` and MySQL `-p` passwords, secret-named URL query values, and well-known token prefixes become `<redacted>`. A secret in any other shape is logged as written.
- `demurrage hooks` prints per-hook stats and findings as JSON, including how long each event made a session wait and how much each hook held it up. `demurrage mcp` serves the same report to an agent as a read-only MCP tool.
- `demurrage select on|off|list|check` switches wrapped hooks off per session, project or globally, with expiry and a protected list. A change takes effect on the hook's next run, with no restart. `select off` refuses a match on a `PreToolUse` or `PermissionRequest` hook, in your settings or a project's, without `--force`, and warns when a match reaches no hook. A gate that can't read its config runs the hook. `select list` prints JSON.
- `demurrage export` sends the log to an OTLP/HTTP backend as spans and per-hook metrics, and `-follow 30s` keeps sending. `contrib/grafana/` holds an example dashboard to import. See `docs/otel.md`.
