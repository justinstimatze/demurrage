package main

import (
	"bytes"
	"crypto/rand"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

//go:embed contrib/grafana/demurrage-hooks.json
var dashboardJSON []byte

const containerName = "demurrage-lgtm"

// lgtmImage is the grafana/otel-lgtm build the dashboard was tested against, pinned by digest so a
// new upstream release can't change what runs. Dependabot doesn't see it; bump it by hand.
const lgtmImage = "grafana/otel-lgtm:0.41.2@sha256:79dbbe04d810bfe93fd0310610a1643ba4ed420e7432143a810e71e9cba2541e"

const (
	dashboardMemory  = "1500m"
	healthWait       = 120 * time.Second
	healthPoll       = 2 * time.Second
	dashboardHistory = "168h" // how much of the log `up` sends
)

// adminPasswordPath holds the Grafana admin password `dashboard up` generated.
func adminPasswordPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "demurrage", "grafana-admin")
}

// adminPassword reads the stored password, generating and storing one (mode 0600) the first time.
func adminPassword() (string, error) {
	p := adminPasswordPath()
	if b, err := os.ReadFile(p); err == nil && len(strings.TrimSpace(string(b))) > 0 {
		return strings.TrimSpace(string(b)), nil
	}
	raw := make([]byte, 18)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	pw := base64.RawURLEncoding.EncodeToString(raw)
	if err := writeFileAtomic(p, []byte(pw+"\n")); err != nil {
		return "", err
	}
	return pw, nil
}

// ensureAdminPassword makes pw Grafana's admin password. Grafana reads GF_SECURITY_ADMIN_PASSWORD only
// when it first creates its database, so a container whose volume predates the stored password still
// has the default, and this changes it.
func ensureAdminPassword(base, pw string) error {
	if grafanaAuthOK(base, pw) {
		return nil
	}
	if !grafanaAuthOK(base, "admin") {
		return fmt.Errorf("the Grafana at %s accepts neither the password in %s nor the default; put the current one in that file", base, adminPasswordPath())
	}
	body, _ := json.Marshal(map[string]string{"oldPassword": "admin", "newPassword": pw, "confirmNew": pw})
	req, _ := http.NewRequest(http.MethodPut, base+"/api/user/password", bytes.NewReader(body))
	req.SetBasicAuth("admin", "admin")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("changing the default Grafana password: %s: %s", resp.Status, b)
	}
	return nil
}

func grafanaAuthOK(base, pw string) bool {
	req, _ := http.NewRequest(http.MethodGet, base+"/api/user", nil)
	req.SetBasicAuth("admin", pw)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// grafanaURL is where the dashboard container listens. DEMURRAGE_GRAFANA overrides it.
func grafanaURL() string {
	if u := os.Getenv("DEMURRAGE_GRAFANA"); u != "" {
		return strings.TrimRight(u, "/")
	}
	return "http://127.0.0.1:3000"
}

// dashboardCmd starts or stops the local Grafana container, so the dashboard costs memory only
// while someone is looking at it. `up` catches the backend up with the hook log before it returns.
func dashboardCmd(args []string) int {
	action := "up"
	if len(args) > 0 {
		action = args[0]
	}
	switch action {
	case "up":
		return dashboardUp()
	case "down":
		if out, err := exec.Command("docker", "stop", containerName).CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "demurrage dashboard: docker stop: %v: %s\n", err, bytes.TrimSpace(out))
			return 1
		}
		fmt.Println("stopped", containerName)
		return 0
	}
	fmt.Fprintln(os.Stderr, "usage: demurrage dashboard [up|down]")
	return 2
}

func dashboardUp() int {
	if _, err := exec.LookPath("docker"); err != nil {
		fmt.Fprintln(os.Stderr, "demurrage dashboard: docker isn't on PATH")
		return 1
	}
	pw, err := adminPassword()
	if err != nil {
		fmt.Fprintln(os.Stderr, "demurrage dashboard: storing the Grafana password:", err)
		return 1
	}
	var out []byte
	if exec.Command("docker", "inspect", containerName).Run() == nil {
		out, err = exec.Command("docker", "start", containerName).CombinedOutput()
	} else {
		// Data lives in a volume, so history survives `dashboard down`. The memory cap keeps it from
		// starving the machine. The ports bind to loopback only.
		out, err = exec.Command("docker", "run", "-d", "--name", containerName, "--memory", dashboardMemory,
			"-e", "GF_SECURITY_ADMIN_PASSWORD="+pw,
			"-p", "127.0.0.1:3000:3000", "-p", "127.0.0.1:4318:4318", "-v", containerName+":/data",
			lgtmImage).CombinedOutput()
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "demurrage dashboard: docker: %v: %s\n", err, bytes.TrimSpace(out))
		return 1
	}
	if err := waitHealthy(grafanaURL()+"/api/health", healthWait); err != nil {
		fmt.Fprintln(os.Stderr, "demurrage dashboard:", err)
		return 1
	}
	if err := ensureAdminPassword(grafanaURL(), pw); err != nil {
		fmt.Fprintln(os.Stderr, "demurrage dashboard:", err)
		return 1
	}
	if os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") == "" && os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT") == "" {
		os.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:4318")
	}
	if code := exportCmd([]string{"-since", dashboardHistory}); code != 0 {
		return code
	}
	if err := importDashboard(grafanaURL(), pw); err != nil {
		fmt.Fprintln(os.Stderr, "demurrage dashboard:", err)
		return 1
	}
	fmt.Printf("dashboard: %s/d/demurrage-hooks (user admin, password in %s)\n", grafanaURL(), adminPasswordPath())
	return 0
}

func waitHealthy(url string, limit time.Duration) error {
	deadline := time.Now().Add(limit)
	for {
		resp, err := http.Get(url)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the dashboard at %s didn't become healthy within %s", url, limit)
		}
		time.Sleep(healthPoll)
	}
}

// importDashboard installs the embedded dashboard, replacing any earlier copy.
func importDashboard(base, pw string) error {
	var dash any
	if err := json.Unmarshal(dashboardJSON, &dash); err != nil {
		return err
	}
	body, _ := json.Marshal(map[string]any{"dashboard": dash, "overwrite": true})
	req, _ := http.NewRequest(http.MethodPost, base+"/api/dashboards/db", bytes.NewReader(body))
	req.SetBasicAuth("admin", pw)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("importing the dashboard: %s: %s", resp.Status, b)
	}
	return nil
}
