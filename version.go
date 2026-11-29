package main

import "runtime/debug"

// version is set by make build and make install, and at release, with -ldflags "-X main.version=$(git describe --tags --always --dirty)".
var version = "dev"

// buildVersion names this build: the ldflags value, else the module version `go install ...@vX.Y.Z`
// records, else the VCS revision of a local `go build`, else "dev".
func buildVersion() string {
	if version != "dev" {
		return version
	}
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return version
	}
	if v := bi.Main.Version; v != "" && v != "(devel)" {
		return v
	}
	var rev, dirty string
	for _, s := range bi.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			if s.Value == "true" {
				dirty = "-dirty"
			}
		}
	}
	if rev != "" {
		return rev[:min(len(rev), 12)] + dirty
	}
	return version
}
