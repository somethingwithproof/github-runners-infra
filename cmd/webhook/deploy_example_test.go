// SPDX-FileCopyrightText: 2026 Thomas Vincent <thomasvincent@gmail.com>
// SPDX-License-Identifier: MIT

package main

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// setExampleEnv replaces the test process's environment with a deployment's
// env.example, so that the caller's settings cannot change the result.
func setExampleEnv(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if key == "" {
			continue
		}
		t.Setenv(key, "") // restores the original value after the test
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			t.Fatalf("%s: not a KEY=value line: %q", path, line)
		}
		t.Setenv(key, value)
	}
}

func TestDeploymentExamplesLoad(t *testing.T) {
	examples, err := filepath.Glob(filepath.Join("..", "..", "deploy", "*", "env.example"))
	if err != nil {
		t.Fatal(err)
	}
	if len(examples) < 3 {
		t.Fatalf("found only %v", examples)
	}
	ports := map[string]string{}
	for _, path := range examples {
		t.Run(filepath.Base(filepath.Dir(path)), func(t *testing.T) {
			setExampleEnv(t, path)
			cfg, err := loadRuntimeConfig()
			if err != nil {
				t.Fatalf("settings do not load: %v", err)
			}
			host, port, err := net.SplitHostPort(cfg.listenAddr)
			if err != nil {
				t.Fatal(err)
			}
			if host != "127.0.0.1" {
				t.Errorf("listens on %q, want the local address only", cfg.listenAddr)
			}
			if other, taken := ports[port]; taken {
				t.Errorf("port %s is also used by %s", port, other)
			}
			ports[port] = path
		})
	}
}

func TestPrivatePoolExample(t *testing.T) {
	setExampleEnv(t, filepath.Join("..", "..", "deploy", "private-pool", "env.example"))
	cfg, err := loadRuntimeConfig()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.allowedPublicRepositories) != 0 {
		t.Errorf("public repositories = %v, want none", cfg.allowedPublicRepositories)
	}
	if deadman := time.Duration(cfg.deadmanShutdownMinutes) * time.Minute; cfg.maxRunnerAge <= deadman {
		t.Errorf("MAX_RUNNER_AGE %s would delete a droplet before its %s shutdown timer", cfg.maxRunnerAge, deadman)
	}
}
