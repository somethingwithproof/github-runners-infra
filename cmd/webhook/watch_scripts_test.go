// SPDX-FileCopyrightText: 2026 Thomas Vincent <thomasvincent@gmail.com>
// SPDX-License-Identifier: MIT

package main

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeBearer is what the fake servers accept. It must never be printed.
const fakeBearer = "fake-bearer"

func scriptPath(t *testing.T, name string, tools ...string) string {
	t.Helper()
	for _, tool := range append(tools, "bash", "curl", "jq") {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed", tool)
		}
	}
	path, err := filepath.Abs(filepath.Join("..", "..", "scripts", name))
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func ago(d time.Duration) string { return time.Now().UTC().Add(-d).Format("2006-01-02T15:04:05Z") }

func TestDeleteTestDropletsScript(t *testing.T) {
	script := scriptPath(t, "delete-test-droplets.sh")
	droplet := func(id int, age time.Duration, tags ...string) map[string]any {
		return map[string]any{"id": id, "name": fmt.Sprintf("d%d", id), "size_slug": "s-1vcpu-1gb", "created_at": ago(age), "tags": tags}
	}
	droplets := []map[string]any{
		droplet(1, 25*time.Hour, "ephemeral"),
		droplet(2, 23*time.Hour, "ephemeral"),
		droplet(3, 900*time.Hour, "smoke-test"),
		droplet(4, 900*time.Hour, "ephemeral", "production"),
		droplet(5, 900*time.Hour, "ephemeral", "managed:terraform"),
		droplet(6, 900*time.Hour, "ephemeral", "runner-controller-example"),
		droplet(7, 900*time.Hour, "ephemeral", "env:prod"),
		droplet(8, 900*time.Hour),
		droplet(10, 900*time.Hour, "ephemeral", "Production"),
		droplet(11, 900*time.Hour, "ephemeral", "Managed:Terraform"),
		droplet(9, 900*time.Hour, "ephemeral", "benchmark"),
	}
	for _, test := range []struct {
		name    string
		args    []string
		env     []string
		body    string
		failID  string
		deleted []string
		want    string
		ok      bool
	}{
		{name: "old test droplets only", deleted: []string{"1", "9"}, want: "deleted 1 d1", ok: true},
		{name: "dry run", args: []string{"--dry-run"}, want: "would delete 9 d9", ok: true},
		{name: "longer limit", env: []string{"TEST_DROPLET_MAX_HOURS=48"}, deleted: []string{"9"}, want: "deleted 9 d9", ok: true},
		{name: "one deletion fails", failID: "1", deleted: []string{"9"}, want: "cannot delete 1 d1"},
		{name: "invalid tag", env: []string{"TEST_DROPLET_TAG=a&b"}, want: "not a valid tag"},
		{name: "zero hours", env: []string{"TEST_DROPLET_MAX_HOURS=0"}, want: "must be a whole number"},
		{name: "unknown argument", args: []string{"--force"}, want: "unknown argument"},
		{name: "hidden dry run", args: []string{"", "--dry-run"}, want: "too many arguments"},
		{name: "unexpected answer", body: `{"message":"no"}`, want: "cannot read the droplet list"},
		{name: "empty answer", body: " ", want: "cannot read the droplet list"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var deleted []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer "+fakeBearer {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				if r.Method == http.MethodDelete {
					id := strings.TrimPrefix(r.URL.Path, "/v2/droplets/")
					if id == test.failID {
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					deleted = append(deleted, id)
					w.WriteHeader(http.StatusNoContent)
					return
				}
				if test.body != "" {
					_, _ = fmt.Fprint(w, test.body)
					return
				}
				// The filter is ignored on purpose: the script must check the tags.
				_ = json.NewEncoder(w).Encode(map[string]any{"droplets": droplets})
			}))
			defer server.Close()
			cmd := exec.Command(script, test.args...)
			cmd.Env = append(os.Environ(), "DIGITALOCEAN_API_URL="+server.URL, "DIGITALOCEAN_TOKEN="+fakeBearer)
			cmd.Env = append(cmd.Env, test.env...)
			output, err := cmd.CombinedOutput()
			if (err == nil) != test.ok {
				t.Errorf("error = %v, want success %t", err, test.ok)
			}
			if !slices.Equal(deleted, test.deleted) {
				t.Errorf("deleted %v, want %v", deleted, test.deleted)
			}
			if !strings.Contains(string(output), test.want) {
				t.Errorf("output %q does not contain %q", output, test.want)
			}
			if strings.Contains(string(output), fakeBearer) {
				t.Error("output contains the token")
			}
		})
	}
}

type queuedJob struct {
	status, label string
	age           time.Duration
}

// fakeGitHub answers the requests of runner-watch.sh and records the alerts.
type fakeGitHub struct {
	t                   *testing.T
	mu                  sync.Mutex
	jobs                []queuedJob
	olderRuns           int
	alerts              []map[string]string
	broken, alertBroken bool
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch path := r.URL.Path; {
	case path == "/app/installations/2/access_tokens", path == "/app/installations/3/access_tokens":
		if strings.Count(r.Header.Get("Authorization"), ".") != 2 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{"token": fakeBearer + strings.Split(path, "/")[3]})
	case strings.HasPrefix(path, "/repos/o/alerts/") && r.Header.Get("Authorization") != "Bearer "+fakeBearer+"3",
		strings.HasPrefix(path, "/repos/o/r/") && r.Header.Get("Authorization") != "Bearer "+fakeBearer+"2":
		w.WriteHeader(http.StatusUnauthorized)
	case path == "/repos/o/r/actions/runs":
		if f.broken {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		// The run with the waiting job is the oldest, so it comes last.
		runs := []map[string]int{}
		for id := 1000; id < 1000+f.olderRuns; id++ {
			runs = append(runs, map[string]int{"id": id})
		}
		runs = append(runs, map[string]int{"id": 7})
		page, err := strconv.Atoi(r.URL.Query().Get("page"))
		if err != nil || page < 1 {
			f.t.Errorf("unexpected page %q", r.URL.RawQuery)
			page = 1
		}
		start := min((page-1)*100, len(runs))
		_ = json.NewEncoder(w).Encode(map[string]any{"workflow_runs": runs[start:min(start+100, len(runs))]})
	case strings.HasPrefix(path, "/repos/o/r/actions/runs/1"):
		_, _ = fmt.Fprint(w, `{"jobs":[]}`)
	case path == "/repos/o/r/actions/runs/7/jobs":
		list := []map[string]any{}
		for _, j := range f.jobs {
			list = append(list, map[string]any{"name": "Unit `x`", "status": j.status, "labels": []string{j.label}, "created_at": ago(j.age), "html_url": "https://example.test/7"})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jobs": list})
	case path == "/repos/o/alerts/actions/workflows/runner-alert.yml/dispatches":
		if f.alertBroken {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var body struct {
			Inputs map[string]string `json:"inputs"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			f.t.Error(err)
		}
		f.alerts = append(f.alerts, body.Inputs)
		w.WriteHeader(http.StatusNoContent)
	default:
		f.t.Errorf("unexpected request %s", path)
		w.WriteHeader(http.StatusNotFound)
	}
}

func TestRunnerWatchScript(t *testing.T) {
	script := scriptPath(t, "runner-watch.sh", "openssl")
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "key.pem")
	encoded := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	if err := os.WriteFile(keyFile, encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	checker := filepath.Join(dir, "check")
	if err := os.WriteFile(checker, []byte("#!/bin/sh\ngrep -q offline \"$1\" && echo could not read the runner releases from GitHub\ngrep -qx RUNNER_VERSION=good \"$1\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	github := &fakeGitHub{t: t}
	server := httptest.NewServer(github)
	defer server.Close()

	const queueTitle, versionTitle, accessTitle = "Jobs are waiting for a runner: pool", "The runner version needs an update: pool", "The runner check cannot read a repository: pool"
	// The steps share the saved state, so they run in order.
	for _, step := range []struct {
		name                string
		jobs                []queuedJob
		version             string
		broken, alertBroken bool
		olderRuns           int
		ok                  bool
		want                []string
	}{
		{name: "nothing waits", ok: true},
		{name: "short wait", jobs: []queuedJob{{"queued", "self-hosted", 9 * time.Minute}}, ok: true},
		{name: "other jobs", jobs: []queuedJob{{"queued", "ubuntu-latest", time.Hour}, {"in_progress", "self-hosted", time.Hour}}, ok: true},
		{name: "alert fails", jobs: []queuedJob{{"queued", "Self-Hosted", 11 * time.Minute}}, alertBroken: true},
		{name: "alert is retried", jobs: []queuedJob{{"queued", "Self-Hosted", 11 * time.Minute}}, ok: true, want: []string{"open " + queueTitle}},
		{name: "same problem", jobs: []queuedJob{{"queued", "self-hosted", 16 * time.Minute}}, ok: true},
		{name: "same problem behind 100 newer runs", jobs: []queuedJob{{"queued", "Pool-Label", 17 * time.Minute}}, olderRuns: 100, ok: true},
		{name: "GitHub fails", broken: true},
		{name: "GitHub fails again", broken: true},
		{name: "GitHub keeps failing", broken: true, want: []string{"open " + accessTitle}},
		{name: "old version while GitHub fails", broken: true, version: "bad", want: []string{"open " + versionTitle}},
		{name: "new version while GitHub fails", broken: true, version: "good", want: []string{"resolved " + versionTitle}},
		{name: "GitHub works", jobs: []queuedJob{{"queued", "pool-label", 18 * time.Minute}}, ok: true, want: []string{"resolved " + accessTitle}},
		{name: "second problem", jobs: []queuedJob{{"queued", "self-hosted", 21 * time.Minute}}, version: "bad", ok: true, want: []string{"open " + versionTitle}},
		{name: "version is unknown", jobs: []queuedJob{{"queued", "self-hosted", 26 * time.Minute}}, version: "offline"},
		{name: "queue is clear", version: "bad", ok: true, want: []string{"resolved " + queueTitle}},
		{name: "version is updated", version: "good", ok: true, want: []string{"resolved " + versionTitle}},
	} {
		github.mu.Lock()
		github.jobs, github.olderRuns, github.broken, github.alertBroken, github.alerts = step.jobs, step.olderRuns, step.broken, step.alertBroken, nil
		github.mu.Unlock()
		cmd := exec.Command(script)
		cmd.Env = append(os.Environ(), "GITHUB_API_URL="+server.URL, "APP_ID=1", "APP_INSTALLATION_ID=2",
			"APP_PRIVATE_KEY_FILE="+keyFile, "ALLOWED_REPOSITORIES= o/r , ", "REQUIRED_LABEL=pool-label", "ALERT_INSTALLATION_ID=3", "WATCH_NAME=pool", "ALERT_REPOSITORY=o/alerts",
			"STATE_DIRECTORY="+dir, "CHECK_RUNNER_VERSION="+checker, "RUNNER_VERSION="+step.version)
		output, err := cmd.CombinedOutput()
		if (err == nil) != step.ok {
			t.Errorf("%s: error = %v, want success %t, output %q", step.name, err, step.ok, output)
		}
		if strings.Contains(string(output), fakeBearer) {
			t.Errorf("%s: output contains the token", step.name)
		}
		github.mu.Lock()
		var got []string
		for _, alert := range github.alerts {
			got = append(got, alert["state"]+" "+alert["title"])
			if strings.Contains(alert["body"], "`") {
				t.Errorf("%s: body %q keeps markup from a job name", step.name, alert["body"])
			}
		}
		if !slices.Equal(got, step.want) {
			t.Errorf("%s: alerts %q, want %q", step.name, got, step.want)
		}
		github.mu.Unlock()
	}
}
