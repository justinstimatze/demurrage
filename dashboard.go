package main

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"
)

//go:embed contrib/grafana/demurrage-hooks.json
var dashboardJSON []byte

const containerName = "demurrage-lgtm"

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
			fmt.Fprintf(os.Stderr, "demurrage dashboard: docker stop: %v: %s", err, out)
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
	var out []byte
	var err error
	if exec.Command("docker", "inspect", containerName).Run() == nil {
		out, err = exec.Command("docker", "start", containerName).CombinedOutput()
	} else {
		// Data lives in a volume, so history survives `dashboard down`. The memory cap keeps it from starving the machine.
		out, err = exec.Command("docker", "run", "-d", "--name", containerName, "--memory", "1500m",
			"-p", "127.0.0.1:3000:3000", "-p", "127.0.0.1:4318:4318", "-v", containerName+":/data",
			"grafana/otel-lgtm:latest").CombinedOutput()
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "demurrage dashboard: docker: %v: %s", err, out)
		return 1
	}
	if err := waitHealthy(grafanaURL()+"/api/health", 120*time.Second); err != nil {
		fmt.Fprintln(os.Stderr, "demurrage dashboard:", err)
		return 1
	}
	if os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") == "" && os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT") == "" {
		os.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:4318")
	}
	if code := exportCmd([]string{"-since", "168h"}); code != 0 {
		return code
	}
	if err := importDashboard(grafanaURL()); err != nil {
		fmt.Fprintln(os.Stderr, "demurrage dashboard:", err)
		return 1
	}
	fmt.Printf("dashboard: %s/d/demurrage-hooks (user admin, password admin)\n", grafanaURL())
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
		time.Sleep(2 * time.Second)
	}
}

// importDashboard installs the embedded dashboard, replacing any earlier copy.
func importDashboard(base string) error {
	var dash any
	if err := json.Unmarshal(dashboardJSON, &dash); err != nil {
		return err
	}
	body, _ := json.Marshal(map[string]any{"dashboard": dash, "overwrite": true})
	req, _ := http.NewRequest(http.MethodPost, base+"/api/dashboards/db", bytes.NewReader(body))
	req.SetBasicAuth("admin", "admin")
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
