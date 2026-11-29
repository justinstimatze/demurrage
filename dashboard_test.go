package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// fakeAdminGrafana accepts one admin password at a time and lets PUT /api/user/password change it.
func fakeAdminGrafana(t *testing.T, pw string) (*httptest.Server, func() string) {
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if u, p, ok := r.BasicAuth(); !ok || u != "admin" || p != pw {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/user/password":
			var b struct{ OldPassword, NewPassword string }
			json.NewDecoder(r.Body).Decode(&b)
			if b.OldPassword != pw {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			pw = b.NewPassword
		case "/api/user", "/api/dashboards/db":
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, func() string { mu.Lock(); defer mu.Unlock(); return pw }
}

func TestAdminPasswordIsGeneratedStoredAndPrivate(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	pw, err := adminPassword()
	if err != nil || len(pw) < 20 || pw == "admin" {
		t.Fatalf("password %q err %v", pw, err)
	}
	fi, err := os.Stat(adminPasswordPath())
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("stored file: %v %v", fi, err)
	}
	if again, _ := adminPassword(); again != pw {
		t.Error("a second call must reuse the stored password")
	}
	if !strings.HasPrefix(adminPasswordPath(), filepath.Join(os.Getenv("HOME"), ".config", "demurrage")) {
		t.Errorf("path %s", adminPasswordPath())
	}
}

func TestEnsureAdminPasswordReplacesTheDefault(t *testing.T) {
	srv, current := fakeAdminGrafana(t, "admin")
	if err := ensureAdminPassword(srv.URL, "s3cret-generated"); err != nil {
		t.Fatal(err)
	}
	if current() != "s3cret-generated" {
		t.Errorf("Grafana still has %q", current())
	}
	if err := importDashboard(srv.URL, "s3cret-generated"); err != nil {
		t.Errorf("import with the new password: %v", err)
	}
	if err := ensureAdminPassword(srv.URL, "s3cret-generated"); err != nil {
		t.Errorf("a second run must accept the password already set: %v", err)
	}
	other, _ := fakeAdminGrafana(t, "someone-elses")
	if err := ensureAdminPassword(other.URL, "s3cret-generated"); err == nil || !strings.Contains(err.Error(), adminPasswordPath()) {
		t.Errorf("a password that is neither ours nor the default must be reported: %v", err)
	}
}
