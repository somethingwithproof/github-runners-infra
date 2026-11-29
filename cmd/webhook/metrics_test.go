// SPDX-FileCopyrightText: 2026 Thomas Vincent <thomasvincent@gmail.com>
// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/thomasvincent/github-runners-infra/internal/budget"
	"github.com/thomasvincent/github-runners-infra/internal/state"
)

func TestMetricsListenerIsOptIn(t *testing.T) {
	setValidRuntimeEnvironment(t)
	cfg, err := loadRuntimeConfig()
	if err != nil {
		t.Fatal(err)
	}
	if newMetricsServer(cfg.metricsAddr, nil, nil, 20, "aws", nil) != nil {
		t.Fatal("unexpected metrics listener")
	}
	t.Setenv("METRICS_ADDR", "127.0.0.1:9090")
	cfg, err = loadRuntimeConfig()
	if err != nil {
		t.Fatal(err)
	}
	srv := newMetricsServer(cfg.metricsAddr, nil, nil, 20, "aws", nil)
	if srv == nil || srv.Addr != "127.0.0.1:9090" {
		t.Fatal("missing configured metrics server")
	}
	w := httptest.NewRecorder()
	srv.Handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/webhook", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("metrics listener served webhook: %d", w.Code)
	}
}

func TestLoadRuntimeConfigValidatesMetricsAddr(t *testing.T) {
	valid := []struct {
		raw  string
		want string
	}{
		{"", ""},
		{"   ", ""},
		{"127.0.0.1:9090", "127.0.0.1:9090"},
		{"  127.0.0.1:9090  ", "127.0.0.1:9090"},
		{"[::1]:9090", "[::1]:9090"},
		{"localhost:9090", "localhost:9090"},
		{"LOCALHOST:9090", "LOCALHOST:9090"},
		{"10.0.1.5:9090", "10.0.1.5:9090"},
		{"172.16.0.5:9090", "172.16.0.5:9090"},
		{"192.168.1.5:9090", "192.168.1.5:9090"},
		{"100.64.0.5:9090", "100.64.0.5:9090"},
		{"[fd00::1]:9090", "[fd00::1]:9090"},
		{"[::ffff:127.0.0.1]:9090", "[::ffff:127.0.0.1]:9090"},
	}
	for _, tc := range valid {
		t.Run("accept/"+tc.raw, func(t *testing.T) {
			setValidRuntimeEnvironment(t)
			t.Setenv("METRICS_ADDR", tc.raw)
			cfg, err := loadRuntimeConfig()
			if err != nil {
				t.Fatalf("loadRuntimeConfig(METRICS_ADDR=%q) error = %v", tc.raw, err)
			}
			if cfg.metricsAddr != tc.want {
				t.Fatalf("metricsAddr = %q, want %q", cfg.metricsAddr, tc.want)
			}
		})
	}

	invalid := []string{
		":9090",
		"0.0.0.0:9090",
		"[::]:9090",
		"[::ffff:0.0.0.0]:9090",
		"203.0.113.10:9090",
		"[2001:db8::1]:9090",
		"[::ffff:8.8.8.8]:9090",
		"example.com:9090",
		"9090",
		"127.0.0.1",
		"127.0.0.1:0",
		"127.0.0.1:70000",
		"127.0.0.1:http",
		"http://127.0.0.1:9090",
	}
	for _, raw := range invalid {
		t.Run("reject/"+raw, func(t *testing.T) {
			setValidRuntimeEnvironment(t)
			t.Setenv("METRICS_ADDR", raw)
			if _, err := loadRuntimeConfig(); err == nil {
				t.Fatalf("loadRuntimeConfig accepted METRICS_ADDR=%q", raw)
			}
		})
	}
}

func TestMetricsServerHandlesNilDependencies(t *testing.T) {
	srv := newMetricsServer("127.0.0.1:9090", nil, nil, 10, "aws", nil)
	w := httptest.NewRecorder()
	srv.Handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	text := w.Body.String()
	for _, want := range []string{
		"budget_blocked_total 0",
		"runner_live 0",
		"runner_live_limit 10",
		`runner_records{provider="aws",state="pending"} 0`,
		"runner_orphan_cleanups_total 0",
	} {
		if !strings.Contains(text, "\n"+want+"\n") {
			t.Errorf("missing %q in scrape:\n%s", want, text)
		}
	}
}

func TestScrapeRunnerLifecycle(t *testing.T) {
	store, err := state.OpenFileStore(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	srv := newMetricsServer("localhost:0", store, nil, 3, "aws", func() uint64 { return 0 })
	ctx := t.Context()
	const key = "private-owner/private-project:42"
	check := func(want ...string) {
		t.Helper()
		w := httptest.NewRecorder()
		srv.Handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		text := w.Body.String()
		if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain; version=0.0.4") {
			t.Fatalf("scrape: %d %s", w.Code, w.Header())
		}
		if strings.Contains(text, "private-") {
			t.Fatal("scrape exposed job information")
		}
		for _, sample := range want {
			if !strings.Contains(text, "\n"+sample+"\n") {
				t.Errorf("missing %q in scrape:\n%s", sample, text)
			}
		}
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	claim := func() {
		t.Helper()
		rec, _, err := store.ClaimNext(ctx, time.Now(), 5)
		must(err)
		if rec == nil {
			t.Fatal("no claim")
		}
	}
	_, err = store.Create(ctx, state.Record{Key: key, Owner: "private-owner", Repository: "private-project", Provider: "aws"})
	must(err)
	check("runner_live 0", "runner_live_limit 3", `runner_records{provider="aws",state="pending"} 1`, "budget_blocked_total 0")
	claim()
	must(store.DeferRateLimitedWork(ctx, key, state.WorkProvision, "private-error", time.Now(), 5))
	claim()
	must(store.MarkProvisionFailed(ctx, key, "private-error", time.Now(), 5))
	check(`runner_rate_limit_deferrals_total{provider="aws"} 1`, `runner_provision_failures_total{provider="aws"} 1`)
	claim()
	must(store.MarkProvisioned(ctx, key, "private-instance", 42, "private-runner"))
	check("runner_live 1", `runner_records{provider="aws",state="provisioned"} 1`)
	must(store.MarkCompleted(ctx, key))
	claim()
	must(store.MarkDeleteFailed(ctx, key, "private-error", time.Now(), 5))
	claim()
	must(store.MarkDeleted(ctx, key))
	must(store.MarkDeleteFailed(ctx, key, "late", time.Now(), 5))
	check("runner_live 0", `runner_records{provider="aws",state="deleted"} 1`, `runner_delete_failures_total{provider="aws"} 1`)
}

func TestMetricsServerHTTPIntegrationAndGracefulShutdown(t *testing.T) {
	store, err := state.OpenFileStore(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})

	tracker, err := budget.NewTracker(budget.Config{
		DailyCapUSD:         1.00,
		ReservationDuration: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := tracker.Reserve(budget.Reservation{
		Key: "secret-org/secret-repo:1", Repository: "secret-org/secret-repo",
		Provider: "aws", Size: "m7i.large", HourlyRateUSD: 0.75,
	}); err != nil {
		t.Fatal(err)
	}
	if err := tracker.Reserve(budget.Reservation{
		Key: "secret-org/secret-repo:2", Repository: "secret-org/secret-repo",
		Provider: "aws", Size: "m7i.large", HourlyRateUSD: 0.75,
	}); !errors.Is(err, budget.ErrBudgetExceeded) {
		t.Fatalf("expected budget cap block, got %v", err)
	}

	ctx := t.Context()
	if _, err := store.Create(ctx, state.Record{
		Key:        "secret-org/secret-repo:1",
		Owner:      "secret-org",
		Repository: "secret-repo",
		Provider:   "ghs_leaked_token_provider",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkProvisioned(ctx, "secret-org/secret-repo:1", "i-secret-instance", 99, "secret-runner"); err != nil {
		t.Fatal(err)
	}

	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	metricsAddr := probe.Addr().String()
	if err := probe.Close(); err != nil {
		t.Fatal(err)
	}

	metricsSrv := newMetricsServer(metricsAddr, store, tracker, 5, "aws", func() uint64 { return 7 })
	webhookSrv := newHTTPServer("127.0.0.1:0", http.NewServeMux())

	processCtx, stopProcess := context.WithCancel(context.Background())
	workerDrained := false
	var workerCtx context.Context
	done := make(chan error, 1)
	go func() {
		done <- serveUntilShutdown(
			processCtx,
			webhookSrv,
			func(ctx context.Context) { workerCtx = ctx },
			func() { workerDrained = workerCtx.Err() != nil },
			webhookSrv.ListenAndServe,
			metricsSrv,
		)
	}()

	transport := &http.Transport{MaxConnsPerHost: 1}
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Timeout: 2 * time.Second, Transport: transport}
	metricsURL := "http://" + metricsAddr + "/metrics"
	var resp *http.Response
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		resp, err = client.Get(metricsURL)
		if err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		stopProcess()
		t.Fatalf("metrics listener did not become ready: %v", err)
	}
	bodyBytes, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr != nil {
		stopProcess()
		t.Fatal(readErr)
	}
	body := string(bodyBytes)

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /metrics status = %d", resp.StatusCode)
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain; version=0.0.4") {
		t.Errorf("Content-Type = %q", resp.Header.Get("Content-Type"))
	}
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q", resp.Header.Get("X-Content-Type-Options"))
	}
	if resp.Header.Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control = %q", resp.Header.Get("Cache-Control"))
	}
	for _, secret := range []string{"secret-org", "secret-repo", "i-secret-instance", "secret-runner", "ghs_leaked_token"} {
		if strings.Contains(body, secret) {
			t.Fatalf("scrape leaked sensitive value %q:\n%s", secret, body)
		}
	}
	for _, want := range []string{
		"budget_blocked_total 1",
		`estimated_spend_usd{window="daily"} 0.750000`,
		"runner_live 1",
		"runner_live_limit 5",
		`runner_records{provider="unknown",state="provisioned"} 1`,
		"runner_orphan_cleanups_total 7",
	} {
		if !strings.Contains(body, "\n"+want+"\n") {
			t.Errorf("missing %q in scrape:\n%s", want, body)
		}
	}

	// Verify method and route isolation on the separate metrics listener.
	for _, tc := range []struct {
		method string
		path   string
		want   int
	}{
		{http.MethodHead, "/metrics", http.StatusOK},
		{http.MethodPost, "/metrics", http.StatusMethodNotAllowed},
		{http.MethodGet, "/webhook", http.StatusNotFound},
		{http.MethodGet, "/health", http.StatusNotFound},
	} {
		req, reqErr := http.NewRequestWithContext(ctx, tc.method, "http://"+metricsAddr+tc.path, nil)
		if reqErr != nil {
			t.Fatal(reqErr)
		}
		r, doErr := client.Do(req)
		if doErr != nil {
			t.Fatalf("%s %s error = %v", tc.method, tc.path, doErr)
		}
		_, _ = io.Copy(io.Discard, r.Body)
		_ = r.Body.Close()
		if r.StatusCode != tc.want {
			t.Errorf("%s %s status = %d, want %d", tc.method, tc.path, r.StatusCode, tc.want)
		}
	}

	stopProcess()
	select {
	case shutdownErr := <-done:
		if shutdownErr != nil {
			t.Fatalf("graceful shutdown error = %v", shutdownErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("serveUntilShutdown did not finish after cancellation")
	}
	if !workerDrained {
		t.Fatal("workers were not canceled and drained")
	}

	// Listener must be closed after shutdown completes.
	if postResp, postErr := client.Get(metricsURL); postErr == nil {
		_ = postResp.Body.Close()
		t.Fatal("metrics listener still accepted connections after shutdown")
	}
}

func TestMetricsServerHardeningBoundsAndConcurrency(t *testing.T) {
	entered := make(chan struct{}, maxConcurrentMetricsScrapes)
	release := make(chan struct{})
	blockScrapes := false
	var blockMu sync.Mutex

	srv := newMetricsServer("127.0.0.1:0", nil, nil, 10, "aws", func() uint64 {
		blockMu.Lock()
		shouldBlock := blockScrapes
		blockMu.Unlock()
		if shouldBlock {
			entered <- struct{}{}
			<-release
		}
		return 1
	})

	if srv.ReadHeaderTimeout <= 0 || srv.ReadTimeout <= 0 || srv.WriteTimeout <= 0 || srv.IdleTimeout <= 0 {
		t.Fatalf("metrics server missing timeouts: %+v", srv)
	}
	if srv.MaxHeaderBytes != maxMetricsHeaderBytes {
		t.Fatalf("MaxHeaderBytes = %d, want %d", srv.MaxHeaderBytes, maxMetricsHeaderBytes)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		_ = srv.Serve(ln)
	}()
	t.Cleanup(func() {
		_ = srv.Close()
		<-serveDone
	})

	baseURL := "http://" + ln.Addr().String()
	transport := &http.Transport{}
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Timeout: 3 * time.Second, Transport: transport}

	t.Run("rejects request body with content-length", func(t *testing.T) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, baseURL+"/metrics", strings.NewReader("unexpected"))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want 413", resp.StatusCode)
		}
	})

	t.Run("rejects chunked request body", func(t *testing.T) {
		pr, pw := io.Pipe()
		go func() {
			_, _ = pw.Write([]byte("chunked"))
			_ = pw.Close()
		}()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, baseURL+"/metrics", pr)
		if err != nil {
			t.Fatal(err)
		}
		req.ContentLength = -1
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want 413", resp.StatusCode)
		}
	})

	t.Run("rejects oversized headers", func(t *testing.T) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, baseURL+"/metrics", nil)
		if err != nil {
			t.Fatal(err)
		}
		// net/http allows 4 KiB of header slop above MaxHeaderBytes before returning 431.
		req.Header.Set("X-Padding", strings.Repeat("a", maxMetricsHeaderBytes+8192))
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusRequestHeaderFieldsTooLarge {
			t.Fatalf("status = %d, want 431", resp.StatusCode)
		}
	})

	t.Run("bounds concurrent scrapes", func(t *testing.T) {
		blockMu.Lock()
		blockScrapes = true
		blockMu.Unlock()
		var wg sync.WaitGroup
		statuses := make([]int, maxConcurrentMetricsScrapes)
		for i := range maxConcurrentMetricsScrapes {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				resp, reqErr := client.Get(baseURL + "/metrics")
				if reqErr != nil {
					t.Errorf("in-flight scrape %d error = %v", idx, reqErr)
					return
				}
				statuses[idx] = resp.StatusCode
				_ = resp.Body.Close()
			}(i)
		}
		for range maxConcurrentMetricsScrapes {
			select {
			case <-entered:
			case <-time.After(2 * time.Second):
				close(release)
				t.Fatal("timed out waiting for concurrent scrapes to saturate semaphore")
			}
		}

		overflowResp, err := client.Get(baseURL + "/metrics")
		if err != nil {
			close(release)
			t.Fatal(err)
		}
		_ = overflowResp.Body.Close()
		if overflowResp.StatusCode != http.StatusServiceUnavailable {
			close(release)
			t.Fatalf("overflow status = %d, want 503", overflowResp.StatusCode)
		}
		if overflowResp.Header.Get("Retry-After") != "1" {
			close(release)
			t.Fatalf("Retry-After = %q, want 1", overflowResp.Header.Get("Retry-After"))
		}

		blockMu.Lock()
		blockScrapes = false
		blockMu.Unlock()
		close(release)
		wg.Wait()

		for i, code := range statuses {
			if code != http.StatusOK {
				t.Errorf("in-flight scrape %d status = %d, want 200", i, code)
			}
		}
	})
}

func TestMetricsBindFailureShutsDownController(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := occupied.Close(); err != nil {
			t.Error(err)
		}
	})
	metrics := newMetricsServer(occupied.Addr().String(), nil, nil, 20, "aws", nil)
	srv := newHTTPServer("127.0.0.1:0", http.NewServeMux())
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var worker context.Context
	err = serveUntilShutdown(ctx, srv, func(ctx context.Context) { worker = ctx }, func() {}, srv.ListenAndServe, metrics)
	if err == nil || worker.Err() == nil || ctx.Err() != nil {
		t.Fatalf("metrics bind failure: err=%v, worker=%v, timeout=%v", err, worker.Err(), ctx.Err())
	}
}
