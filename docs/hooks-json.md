# The `demurrage hooks` JSON

`demurrage hooks` and the MCP tool `hook_report` return the same object. Times are in milliseconds. A hook's name is its event and its command with the program path shortened, as in `Stop | slow_hook.py stop`.

## Top level

| Field | What it holds |
| --- | --- |
| `log` | The hook log that was read. |
| `since` | The start of the window, in RFC 3339. |
| `runs` | Runs in the window, skipped runs excluded. |
| `method` | How runs are grouped into event instances, in one sentence. |
| `events` | One entry per event, described below. |
| `hooks` | One entry per hook, sorted by `held_up_ms` and then by `wall_ms.total`, cut to `-top`. |
| `findings` | How many findings all hooks in the window carry, including hooks past the `-top` cut. |
| `notes` | Plain-text notes, such as an empty window or hooks whose mode is unknown. Absent when there are none. |
| `unwrapped` | Hooks in project settings files that git tracks, which the wrapper can't measure: `file`, `event` and `hook` for each. |

## `events`

Hooks of one event run in parallel. Runs of one event in one session that start within 300 ms of each other count as one instance, and an instance waits for its slowest foreground hook.

| Field | What it holds |
| --- | --- |
| `event` | The event name, such as `Stop`. |
| `instances` | Instances in the window. |
| `wait_ms` | `total`, `mean`, `p95` and `max` of each instance's wait. |

## `hooks`

| Field | What it holds |
| --- | --- |
| `event`, `hook` | The event, and the hook's name. |
| `mode` | `sync`, `async`, `mixed`, or `unknown` for runs wrapped before the wrapper recorded the mode. `mixed` usually means the hook was made async inside the window; its earlier foreground runs still count toward `held_up_ms`. |
| `runs` | Runs that started. |
| `wall_ms` | `total`, `mean`, `p95` and `max` wall time per run. |
| `cpu_ms` | User plus system CPU over all runs. |
| `ctx_chars` | Characters the hook put into context over all runs. |
| `failed` | Runs that exited nonzero, other than 137 and 143. A deliberate block (exit 2) and a command not found (127) count here. |
| `killed` | Runs that exited 137 or 143, a kill or a timeout. |
| `held_up_ms` | Over the instances where this hook was the slowest foreground hook, how much longer it ran than the next slowest. This is the time removing or backgrounding it would save. |
| `slowest_in_event` | Instances where this hook was the slowest foreground hook. |
| `skipped` | Runs a `select` rule switched off. Absent when zero. These runs are in no other figure. |
| `recent` | The last hour: `hours`, `runs`, `mean_ms`, `p95_ms`, and `async`, how many of those runs were async. Absent when the hook didn't run in it. |
| `findings` | A list of `rule` and `message`. Absent when there are none. |

## Findings

The thresholds are constants at the top of `hooks.go`.

| `rule` | When it applies |
| --- | --- |
| `slow-foreground` | A hook not marked async that averages over 2,000 ms and held up its event by at least 60 s in the window. The average is the last hour's once that hour has 3 runs, and a hook whose runs in that hour were all async isn't reported, so a fixed hook drops out within the hour. |
| `killed` | Any run was killed. |
| `failing` | At least 3 runs failed, and they are at least 20% of all runs. |
| `context-heavy` | At least 10 runs, injecting at least 2,000 characters per run on average. |
