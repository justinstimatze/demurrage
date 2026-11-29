# Contributing to demurrage

`make check` runs what CI runs: gofmt, `go vet`, staticcheck, govulncheck and the tests under `-race`. `docs/roadmap.md` lists what the report doesn't measure yet, and `docs/design/select.md` explains why `select` works the way it does.

## Rules for working here

- Send large output to a log file and read the file.
- Never print or commit transcript text. The report prints counts and hook names, and the hook log holds no stdin, stdout or stderr text. A test in `scan_test.go` and one in `e2e_test.go` keep it that way.
- Test fixtures use made-up hook names and paths, never ones copied from a real setup.
- The docs follow the writing rules in `voice/docs.effigy`. If you have the tools, check changed markdown against them with [cope](https://github.com/justinstimatze/cope) (`cope-gate -rules voice/docs.effigy -check <file>`), and with [basanite](https://github.com/justinstimatze/basanite) (`basanite check <file>`). Neither is needed to build or test.

## Run the tests

Run `go test ./...`. The end-to-end tests build the binary and drive it as Claude Code and a user would. Every test runs with `HOME` set to an empty temp directory, so none of them can touch your `~/.claude`.

To see which code those tests reach, build an instrumented binary and point the tests at it:

```bash
dir=$(mktemp -d)
mkdir "$dir/cov"
go build -cover -o "$dir/demurrage" .
GOCOVERDIR="$dir/cov" DEMURRAGE_TEST_BIN="$dir/demurrage" go test ./...
go tool covdata percent -i="$dir/cov"
```
