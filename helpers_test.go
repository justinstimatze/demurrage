package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// jl marshals v as one transcript line.
func jl(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// capture returns what fn writes to os.Stdout.
func capture(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	done := make(chan string)
	go func() {
		var b bytes.Buffer
		io.Copy(&b, r)
		done <- b.String()
	}()
	fn()
	w.Close()
	os.Stdout = old
	return <-done
}

var builtBin string

// TestMain builds the real binary once, so the end-to-end tests drive `demurrage run` and
// `demurrage install` exactly as Claude Code and a user would.
//
// Set DEMURRAGE_TEST_BIN to a prebuilt binary to test that instead; build it with `go build -cover`
// and set GOCOVERDIR to also measure the code those end-to-end tests exercise (see README).
func TestMain(m *testing.M) {
	if p := os.Getenv("DEMURRAGE_TEST_BIN"); p != "" {
		builtBin = p
		os.Exit(m.Run())
	}
	dir, err := os.MkdirTemp("", "demurrage-test-")
	if err != nil {
		panic(err)
	}
	builtBin = filepath.Join(dir, "demurrage")
	if out, err := exec.Command("go", "build", "-o", builtBin, ".").CombinedOutput(); err != nil {
		os.Stderr.Write(out)
		os.RemoveAll(dir)
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}
