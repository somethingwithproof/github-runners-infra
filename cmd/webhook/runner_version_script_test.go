// SPDX-FileCopyrightText: 2026 Thomas Vincent <thomasvincent@gmail.com>
// SPDX-License-Identifier: MIT

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCheckRunnerVersionScript(t *testing.T) {
	for _, tool := range []string{"bash", "curl", "jq"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed", tool)
		}
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "check-runner-version.sh"))
	if err != nil {
		t.Fatal(err)
	}
	release := func(version string, daysAgo int, prerelease bool) string {
		// One hour more than whole days, to catch rounding at the limit.
		published := time.Now().UTC().Add(-time.Duration(daysAgo*24+1) * time.Hour).Format("2006-01-02T15:04:05Z")
		return fmt.Sprintf(`{"tag_name":"v%s","published_at":%q,"draft":false,"prerelease":%t}`, version, published, prerelease)
	}
	// 2.10.0 sorts before 2.9.0 as text, so this also checks numeric comparison.
	releases := filepath.Join(t.TempDir(), "releases.json")
	body := "[" + strings.Join([]string{
		release("2.11.0", 5, true),
		release("2.10.1", 10, false),
		release("2.10.0", 40, false),
		release("2.9.0", 100, false),
	}, ",") + "]"
	if err := os.WriteFile(releases, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("no answer from GitHub", func(t *testing.T) {
		settings := filepath.Join(t.TempDir(), "env")
		if err := os.WriteFile(settings, []byte("RUNNER_VERSION=2.10.1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(script, settings)
		cmd.Env = append(os.Environ(), "RELEASES_URL=file://"+releases+".missing")
		output, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(output), "could not read the runner releases") {
			t.Errorf("error = %v, output %q", err, output)
		}
	})

	for _, test := range []struct {
		name, settings, maxAge, want string
		ok                           bool
	}{
		{"latest", "RUNNER_VERSION=2.10.1\n", "30", "current enough (latest is 2.10.1)", true},
		{"recently superseded", "RUNNER_VERSION=2.10.0\n", "30", "current enough (latest is 2.10.1)", true},
		{"double quotes", "RUNNER_VERSION=\"2.10.1\"\n", "30", "current enough (latest is 2.10.1)", true},
		{"single quotes", "RUNNER_VERSION='2.10.1'\n", "30", "current enough (latest is 2.10.1)", true},
		{"unmatched quote", "RUNNER_VERSION=\"2.10.1\n", "30", "no valid RUNNER_VERSION", false},
		{"too old", "RUNNER_VERSION=2.9.0\n", "30", "superseded 40 days ago; update to 2.10.1", false},
		{"an hour over the limit", "RUNNER_VERSION=2.9.0\n", "40", "superseded 40 days ago", false},
		{"below the limit", "RUNNER_VERSION=2.9.0\n", "41", "current enough", true},
		{"invalid limit", "RUNNER_VERSION=2.9.0\n", "soon", "MAX_AGE_DAYS must be", false},
		{"unknown", "RUNNER_VERSION=2.12.0\n", "30", "not a listed release", false},
		{"missing", "OTHER_SETTING=do-not-print\n", "30", "no valid RUNNER_VERSION", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			settings := filepath.Join(t.TempDir(), "env")
			if err := os.WriteFile(settings, []byte(test.settings), 0o600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(script, settings)
			cmd.Env = append(os.Environ(), "RELEASES_URL=file://"+releases, "MAX_AGE_DAYS="+test.maxAge)
			output, err := cmd.CombinedOutput()
			if (err == nil) != test.ok {
				t.Errorf("error = %v, want success %t", err, test.ok)
			}
			if !strings.Contains(string(output), test.want) {
				t.Errorf("output %q does not contain %q", output, test.want)
			}
			if strings.Contains(string(output), "do-not-print") {
				t.Error("output contains another setting")
			}
		})
	}
}
