# A worked example: one day on a heavy setup

This page walks through one day of demurrage output from the author's own machine, which runs a few dozen hooks across every event, and the changes it supported, in the order they paid off. The hooks are described by what they do rather than by name. Each section gives the numbers, the setting and what you give up.

The numbers come from two sources: a day of transcripts ending 2026-11-27, and the hook log from the same afternoon. Produce the same tables for your own setup with `demurrage -days 1`.

## Check the scale first

Hook output was 4.3% of the day's input-side spend: 255.5M input-token equivalents out of 5,915M across every reply. Removing every context row in the table below would have saved about 1% of input spend (59.6M of 5,915M). Wall time and CPU were the larger costs, so that's where to start.

| Hook | Event | What it cost | Change |
| --- | --- | --- | --- |
| A transcript-scoring hook | `Stop` | 30.7 s mean, 87.4 s p95, 10,988 CPU seconds | Make it async |
| A second transcript-scoring hook | `Stop` | 25.3 s mean, 69.4 s p95, 9,579 CPU seconds | Make it async |
| A memory-store path checker | `UserPromptSubmit` | 8.5 s mean per prompt, 36.6M cost | Skip it outside its project, and batch its `git` calls |
| Two session-start notices over 3,000 tokens | `SessionStart` | 16.7M and 6.3M cost | Shrink to a pointer |

The `Stop` rows' times come from the hook log, and the costs in tokens from the transcripts.

## Make slow `Stop` hooks async

The two scoring hooks ran 485 times each in that log and never printed to stdout. Both exited 0 except for 3 runs each that were killed. A hook that never blocks and never injects gains nothing from holding up the turn.

Set `"async": true` on each entry in `~/.claude/settings.json`:

```json
{
  "type": "command",
  "command": "python3 /path/to/slow_hook.py stop",
  "async": true
}
```

Together they added about 43 s to the end of every turn in the day's transcripts (23.4 s and 20.0 s means over about 13,900 turns each, from the transcripts' `Stop` durations), and 56 s in the hook log. That time goes away. A session reads its settings at start, so one started before the change keeps waiting until it restarts. Confirm with the `Stop hooks the turn waited on` table: an async hook shows turns in the `async` column and none added to `waited`.

What you give up: a prompt typed before the async run finishes can read state the hook hasn't written yet. That's harmless when the hook's output is picked up by a separate `UserPromptSubmit` hook on a later turn, which is how both of these worked.

The CPU cost stays where it was: both hooks re-read the whole transcript on every `Stop`, so async moves the work off the turn and leaves it on the machine. The fix is to parse only the lines added since the last run. When one of these hooks made that change, a 3.0 GB transcript took 21.4 s to parse from scratch and 0.82 s on the next `Stop`.

## Scope a per-prompt hook to the project it serves

The path checker added 8.5 s on average to every prompt, with a p95 of 14.7 s, across 628 prompts. It checks one project's memory store but ran in every project, and it was the second-largest context cost.

Two changes cut it. The hook now returns at once when the session's working directory is outside that project, which takes a run elsewhere to about 0.24 s, mostly interpreter start-up. Inside the project it ran `git ls-files` once per cited path, 155 calls at about 65 ms each, and listed the sibling directories again for each one. One `git ls-files` and one cached listing took a run there from 15.2 s to 0.7 s, with identical output.

## Repeated injections weren't worth chasing

Two per-prompt hooks injected 158 to 265 tokens on nearly every prompt and together cost 56M. Over the day, 39% of one's injections and 47% of the other's repeated the previous injection in the same session. Printing nothing on a repeat would have saved about 24M, 0.4% of input-side spend. That's only worth doing while you're already editing the hook.

## Shrink the session-start blocks

Two `SessionStart` notices were about 3,500 tokens each: one fired 397 times for 16.7M, the other 147 times for 6.3M. Subagents and resumed sessions pay for them again. Replace each with a one-line pointer to a file the session can read when it needs it.

The largest row of the day, at 60.2M, was a third session-start block that had already been removed from `settings.json`. The transcripts still charged it to the sessions it ran in, and the hook log has no run of it.

## Leave the gates alone

The `PreToolUse` gates, such as a shell-command guard and a git leak check, ran in 50 to 130 ms each. Across 3,075 runs they cost less than any row above.

## Limits of these numbers

- Model spend isn't measured. Seven of the hooks' binaries contain an Anthropic endpoint, and nothing yet says how often any of them calls a model.
- The log covers about 6.5 hours of one machine, so treat its timings as a sample.
- A reply counts as a cache rewrite when it wrote more than it read. That is a heuristic. Treat the `rewrites` column as a ranking, not a count.
- 79% of injections were matched to a command. The rest come from transcript records that name a hook only as `command hook N`, and they appear as rows starting with `?`.

## Next steps

- Run `demurrage install --apply` if you haven't, so the next report covers every `Stop` hook.
- Read `docs/roadmap.md` for what is still unmeasured.
