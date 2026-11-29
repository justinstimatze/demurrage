# Contributing to demurrage

`go test ./...` runs every test in a few seconds. `docs/roadmap.md` lists what the report doesn't measure yet, and `docs/design/select.md` explains why `select` works the way it does.

## Rules for working here

- Send large output to a log file and read the file.
- Never print or commit transcript text. The report prints counts and hook names, and the wrapper log holds no stdin, stdout or stderr text. A test in `scan_test.go` and one in `e2e_test.go` keep it that way.
- Test fixtures use made-up hook names and paths, never ones copied from a real setup.
- Check changed markdown with [cope](https://github.com/justinstimatze/cope) (`cope-gate -rules voice/docs.effigy -check <file>`) and [basanite](https://github.com/justinstimatze/basanite) (`basanite check <file>`).
