# Send hook runs to an OpenTelemetry backend

`demurrage export` sends the wrapper log to any OTLP/HTTP backend as one span per hook run and as per-hook metrics. A backend gives you what the text report can't: a trend over days, and a chart of what each hook costs. The spans show what happened in one turn. The metrics answer which hooks to change, and the dashboard in `contrib/grafana/` is built on them.

## Before you begin

Run `demurrage install --apply` so the wrapper log exists. The simplest backend is Grafana's all-in-one container, which `demurrage dashboard` manages. It needs Docker and about 1 GB of memory, so run it only while you browse:

```bash
demurrage dashboard up
```

`up` starts the container, creating it the first time from a pinned `grafana/otel-lgtm` image, with a data volume and a 1.5 GB cap. Its ports, 3000 for Grafana and 4318 for OTLP, bind to 127.0.0.1 only. It then sends the last seven days of the log, imports the dashboard in `contrib/grafana/` and prints its address. Grafana is at `http://127.0.0.1:3000`, user `admin`. The password is generated on the first `up` and kept in `~/.config/demurrage/grafana-admin` (mode 0600). A container created before that file existed still has the password `admin`, and `up` changes it. When you're done:

```bash
demurrage dashboard down
```

`down` stops the container and frees the memory. The data stays in the volume, and the next `up` sends only what was logged since. `DEMURRAGE_GRAFANA` points `up` at a Grafana that is not on port 3000.

To use another backend, it must accept OTLP/HTTP for metrics as well as traces. Jaeger accepts traces only, so `demurrage export` against it reports an error for the metrics on every pass.

## Export once

```bash
OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:4318 demurrage export
```

The command prints how many runs it sent. It records its position in `hooks.jsonl.otlp-offset`, so the next run sends only new lines. If the backend refuses a batch, the position stays put and the next run resends it.

`-since 168h` skips runs older than that, which keeps a first run from sending months of history. `demurrage export` reads the standard OpenTelemetry settings, so `OTEL_EXPORTER_OTLP_HEADERS` carries an API key for a hosted backend. It refuses to start without an endpoint.

## What the dashboard shows

It answers one question: which hooks cost the most, and in what. Its panels are seconds spent per hook, the slowest runs (p95) per hook, characters added to context per hook, CPU seconds per hook, hook time over time by event, and runs that were killed. Only a foreground hook holds up a turn. Spans and metrics carry `claude_code.hook.async` (`true`, `false`, or `unknown` for a run logged before the wrapper recorded its mode), but the panels don't split on it yet, so filter on it before treating a top row's seconds as time you waited. Totals count from the first export. The trend panel has a point for each export, so it's coarse unless `-follow` keeps sending.

## Metrics

All metrics carry `claude_code.hook.event`, `claude_code.hook.name` and `claude_code.hook.async`, and the totals are cumulative.

| Metric | Prometheus name | Meaning |
| --- | --- | --- |
| `demurrage.hook.duration` | `demurrage_hook_duration_seconds` | Histogram of wall time per run. |
| `demurrage.hook.cpu` | `demurrage_hook_cpu_seconds_total` | User plus system CPU. |
| `demurrage.hook.context` | `demurrage_hook_context_total` | Characters put into context. |
| `demurrage.hook.killed` | `demurrage_hook_killed_total` | Runs that were killed or not found. |

## Keep it running

Only do this if the machine has memory to spare for a backend that never stops. Otherwise use `demurrage dashboard up` when you want to look.

The wrapper never sends anything itself, so a hook doesn't wait on a network call. Nothing reaches the backend until `demurrage export` runs, so run it on a loop:

```bash
demurrage export -follow 30s
```

To keep it alive across logins, install the systemd user unit in `contrib/`. Write the endpoint to `~/.config/demurrage/export.env` first, as the unit's comments show, then run:

```bash
mkdir -p ~/.config/systemd/user && cp contrib/demurrage-export.service ~/.config/systemd/user/ && systemctl --user enable --now demurrage-export
```

The unit sends the last seven days and then follows the log. It calls `~/go/bin/demurrage`, the place `go install` puts it. Edit `ExecStart` if yours is elsewhere. `systemctl --user status demurrage-export` shows whether it is sending.

## What a span carries

Each span is named `hook <event> | <hook>` and lasts as long as the hook ran. All hooks of one turn share a trace id: a turn starts at a prompt's first `UserPromptSubmit` hook, and hooks that run before the first prompt form their own trace. A hook belongs to the turn it started in, even if it finished after the next prompt. Attributes:

| Attribute | Value |
| --- | --- |
| `claude_code.hook.event` | The event, such as `Stop`. |
| `claude_code.hook.name` | The hook's short name. |
| `claude_code.hook.async` | `true`, `false` or `unknown`. |
| `claude_code.tool.name` | The tool, on tool events. |
| `session.id` | The Claude Code session. |
| `process.exit.code` | The hook's exit code. |
| `demurrage.cpu_ms` | User plus system CPU time. |
| `demurrage.maxrss_kb` | Peak memory. |
| `demurrage.out_bytes` | Bytes written to stdout. |
| `demurrage.ctx_chars` | Characters the hook put into context. |

A span's status is an error when the hook was killed or not found (exit 143, 137 or 127). A deliberate block is not an error. The span carries no hook output. Its name holds the hook's short name: the command with its program path shortened and any leading `NAME=value` dropped. The arguments stay in it, redacted the same way as the log.

## Limits

- A first export of a large log is the heavy one: replaying about 324,000 runs took 1.25 GB of memory for 5 seconds, so memory grows with the number of runs replayed. Use `-since` to bound it.
- I haven't confirmed that Grafana's Tempo returns the spans in its search, so use the metrics and dashboard there, and Jaeger if you want to browse individual traces.
- Plugin hooks and hooks in committed project settings files aren't wrapped, so they send nothing.
