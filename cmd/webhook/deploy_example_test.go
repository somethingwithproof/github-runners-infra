// SPDX-FileCopyrightText: 2026 Thomas Vincent <thomasvincent@gmail.com>
// SPDX-License-Identifier: MIT

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thomasvincent/github-runners-infra/internal/compute"
)

// setExampleEnv applies a deployment's env.example to the test process.
func setExampleEnv(t *testing.T, pool string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "deploy", pool, "env.example"))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			t.Fatalf("%s: not a KEY=value line: %q", pool, line)
		}
		t.Setenv(key, value)
	}
}

func TestDeploymentExamplesLoad(t *testing.T) {
	addresses := map[string]string{}
	for _, pool := range []string{"kadupul", "mantl", "private-pool"} {
		t.Run(pool, func(t *testing.T) {
			setExampleEnv(t, pool)
			cfg, err := loadRuntimeConfig()
			if err != nil {
				t.Fatalf("settings do not load: %v", err)
			}
			if other, taken := addresses[cfg.listenAddr]; taken {
				t.Fatalf("listens on %s, which %s also uses", cfg.listenAddr, other)
			}
			addresses[cfg.listenAddr] = pool
		})
	}
}

func TestPrivatePoolExample(t *testing.T) {
	setExampleEnv(t, "private-pool")
	cfg, err := loadRuntimeConfig()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.allowedPublicRepositories) != 0 {
		t.Fatalf("public repositories = %v, want none", cfg.allowedPublicRepositories)
	}
	if cfg.maxRunnerAge <= compute.DefaultDeadmanShutdownMinutes*time.Minute {
		t.Fatalf("MAX_RUNNER_AGE %s would delete a droplet before its own shutdown timer", cfg.maxRunnerAge)
	}
}
