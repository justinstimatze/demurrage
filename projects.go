package main

// Project settings files. `demurrage install` wraps the hooks in a project's .claude/settings.local.json,
// and in a .claude/settings.json that git doesn't track, because nobody else shares those files. A file
// git tracks is committed for the whole team, so it is only reported. Projects are found from the working
// directories Claude Code recorded in its transcripts.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	defaultProjectAge = 30 * 24 * time.Hour
	transcriptHead    = 64 << 10 // bytes read from the start of each transcript
)

// Git states of a project settings file.
const (
	gitTracked   = "tracked"
	gitUntracked = "untracked"
	gitNone      = "none"    // not in a repository
	gitUnknown   = "unknown" // git could not say; treated as tracked
)

// projSettings is one project settings file that exists on disk.
type projSettings struct {
	Path   string
	Source string // "project-local" or "project"
	Git    string
}

// writable reports whether install may rewrite the file: only one git doesn't track.
func (p projSettings) writable() bool { return p.Git == gitUntracked || p.Git == gitNone }

// projectSettings finds the project settings files of every directory a recent transcript ran in.
func projectSettings(home string, maxAge time.Duration) []projSettings {
	return projectSettingsIn(home, filepath.Join(home, ".claude", "projects"), maxAge)
}

func projectSettingsIn(home, projectsDir string, maxAge time.Duration) []projSettings {
	if maxAge <= 0 {
		maxAge = defaultProjectAge
	}
	transcripts, _ := filepath.Glob(filepath.Join(projectsDir, "*", "*.jsonl"))
	cutoff := time.Now().Add(-maxAge)
	dirs := map[string]bool{}
	for _, t := range transcripts {
		if fi, err := os.Stat(t); err != nil || fi.ModTime().Before(cutoff) {
			continue
		}
		for _, d := range transcriptCwds(t) {
			if !strings.HasPrefix(d, filepath.Join(home, ".cache")+string(filepath.Separator)) { // scratch directories, not projects
				dirs[d] = true
			}
		}
	}
	var all []string
	for d := range dirs {
		all = append(all, d)
	}
	sort.Strings(all)
	return settingsFilesFor(home, all)
}

// transcriptCwds returns the distinct cwd values in the first 64 KB of a transcript.
func transcriptCwds(path string) []string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	buf, _ := io.ReadAll(io.LimitReader(f, transcriptHead))
	var out []string
	seen := map[string]bool{}
	sc := bufio.NewScanner(bytes.NewReader(buf))
	sc.Buffer(make([]byte, 0, transcriptHead), transcriptHead)
	for sc.Scan() {
		var r struct {
			Cwd string `json:"cwd"`
		}
		if json.Unmarshal(sc.Bytes(), &r) != nil || r.Cwd == "" || !filepath.IsAbs(r.Cwd) || seen[r.Cwd] {
			continue // a record cut off at the read limit fails to parse and is skipped
		}
		seen[r.Cwd] = true
		out = append(out, filepath.Clean(r.Cwd))
	}
	return out
}

// settingsFilesFor lists the .claude settings files that exist in each directory and in each ancestor
// up to home, leaving out home itself, whose .claude is the user config.
func settingsFilesFor(home string, dirs []string) []projSettings {
	home = filepath.Clean(home)
	seen := map[string]bool{}
	var out []projSettings
	for _, d := range dirs {
		d = filepath.Clean(d)
		chain := []string{d}
		if strings.HasPrefix(d, home+string(filepath.Separator)) {
			chain = chain[:0]
			for x := d; x != home && x != filepath.Dir(x); x = filepath.Dir(x) {
				chain = append(chain, x)
			}
		}
		for _, x := range chain {
			for _, f := range []struct{ name, source string }{{"settings.local.json", "project-local"}, {"settings.json", "project"}} {
				p := filepath.Join(x, ".claude", f.name)
				if seen[p] {
					continue
				}
				seen[p] = true
				if fi, err := os.Stat(p); err != nil || !fi.Mode().IsRegular() {
					continue
				}
				out = append(out, projSettings{Path: p, Source: f.source, Git: gitState(p)})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// gitState asks git whether a file is tracked, from the file's own directory.
func gitState(path string) string {
	dir, rel := filepath.Dir(path), filepath.Base(path)
	cmd := exec.Command("git", "-C", dir, "ls-files", "--error-unmatch", "--", rel)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return gitTracked
	}
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return gitUnknown
	}
	switch {
	case ee.ExitCode() == 1:
		return gitUntracked
	case strings.Contains(stderr.String(), "not a git repository"):
		return gitNone
	}
	return gitUnknown
}

// countCommandHooks counts the command hooks in a settings file.
func countCommandHooks(path string) (int, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	var s map[string]any
	if err := json.Unmarshal(raw, &s); err != nil {
		return 0, err
	}
	return rewriteHooks(s, func(string, bool) (string, bool) { return "", true }), nil
}

type unwrappedHook struct {
	File  string `json:"file"`
	Event string `json:"event"`
	Hook  string `json:"hook"`
}

// unwrappedHooks lists the command hooks in the project files git tracks, which the wrapper can't reach.
func unwrappedHooks(home string) []unwrappedHook {
	out := []unwrappedHook{}
	for _, pf := range projectSettings(home, defaultProjectAge) {
		if pf.writable() {
			continue
		}
		hs, err := settingsHooks(pf.Path)
		if err != nil {
			continue
		}
		for _, h := range hs {
			out = append(out, unwrappedHook{File: pf.Path, Event: h.event, Hook: hookLabel(h.event, h.cmd)})
		}
	}
	return out
}
