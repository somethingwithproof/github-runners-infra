// SPDX-FileCopyrightText: 2026 Thomas Vincent <thomasvincent@gmail.com>
// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/thomasvincent/github-runners-infra/internal/budget"
	"github.com/thomasvincent/github-runners-infra/internal/state"
)

const (
	maxConcurrentMetricsScrapes = 8
	maxMetricsHeaderBytes       = 16 << 10
)

// RFC 6598 shared address space, commonly used by private overlays.
var cgnatPrefix = netip.PrefixFrom(netip.AddrFrom4([4]byte{100, 64, 0, 0}), 10)

func validateMetricsAddr(raw string) (string, error) {
	addr := strings.TrimSpace(raw)
	if addr == "" {
		return "", nil
	}
	host, portText, err := net.SplitHostPort(addr)
	if err != nil {
		return "", fmt.Errorf("METRICS_ADDR must be host:port: %w", err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return "", fmt.Errorf("METRICS_ADDR port must be between 1 and 65535")
	}
	if host == "" {
		return "", fmt.Errorf("METRICS_ADDR must bind localhost or a loopback/private IP address, not a wildcard")
	}
	if !strings.EqualFold(host, "localhost") {
		ip, parseErr := netip.ParseAddr(host)
		if parseErr != nil {
			return "", fmt.Errorf("METRICS_ADDR must bind localhost or a loopback/private IP address, got %q", host)
		}
		ip = ip.Unmap()
		if ip.IsUnspecified() || (!ip.IsLoopback() && !ip.IsPrivate() && !ip.IsLinkLocalUnicast() && !cgnatPrefix.Contains(ip)) {
			return "", fmt.Errorf("METRICS_ADDR must bind localhost or a loopback/private IP address, got %q", host)
		}
	}
	return addr, nil
}

func hasRequestBody(r *http.Request) bool {
	if r.ContentLength > 0 {
		return true
	}
	if r.ContentLength < 0 && r.Body != nil {
		var buf [1]byte
		n, err := r.Body.Read(buf[:])
		return n > 0 || (err != nil && !errors.Is(err, io.EOF))
	}
	return false
}

func newMetricsServer(addr string, store *state.FileStore, tracker *budget.Tracker, limit int, provider string, orphanCleanups func() uint64) *http.Server {
	if addr == "" {
		return nil
	}
	inFlight := make(chan struct{}, maxConcurrentMetricsScrapes)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		if hasRequestBody(r) {
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("Connection", "close")
			http.Error(w, "request body not allowed", http.StatusRequestEntityTooLarge)
			return
		}
		select {
		case inFlight <- struct{}{}:
			defer func() { <-inFlight }()
		default:
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("Retry-After", "1")
			http.Error(w, "too many concurrent scrapes", http.StatusServiceUnavailable)
			return
		}

		snap := store.Metrics(provider)
		var cleanups uint64
		if orphanCleanups != nil {
			cleanups = orphanCleanups()
		}

		var buf bytes.Buffer
		appendBudgetMetrics(&buf, tracker)
		_, _ = fmt.Fprintf(&buf, "# TYPE runner_live gauge\nrunner_live %d\n# TYPE runner_live_limit gauge\nrunner_live_limit %d\n", snap.Live, limit)
		_, _ = fmt.Fprintln(&buf, "# TYPE runner_records gauge")
		providers := slices.Sorted(maps.Keys(snap.Providers))
		for _, p := range providers {
			for _, status := range []state.Status{state.StatusPending, state.StatusProvisioning, state.StatusProvisioned, state.StatusCompleted, state.StatusDeleting, state.StatusDeleted, state.StatusFailed, state.StatusOrphaned} {
				_, _ = fmt.Fprintf(&buf, "runner_records{provider=%q,state=%q} %d\n", p, status, snap.Providers[p].Records[status])
			}
		}
		for _, metric := range []struct {
			name  string
			value func(state.ProviderCounters) uint64
		}{
			{"runner_provision_failures_total", func(c state.ProviderCounters) uint64 { return c.ProvisionFailures }},
			{"runner_delete_failures_total", func(c state.ProviderCounters) uint64 { return c.DeleteFailures }},
			{"runner_rate_limit_deferrals_total", func(c state.ProviderCounters) uint64 { return c.RateLimitDeferrals }},
		} {
			_, _ = fmt.Fprintf(&buf, "# TYPE %s counter\n", metric.name)
			for _, p := range providers {
				_, _ = fmt.Fprintf(&buf, "%s{provider=%q} %d\n", metric.name, p, metric.value(snap.Providers[p].ProviderCounters))
			}
		}
		_, _ = fmt.Fprintf(&buf, "# TYPE runner_orphan_cleanups_total counter\nrunner_orphan_cleanups_total %d\n", cleanups)

		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(buf.Bytes())
	})
	srv := newHTTPServer(addr, mux)
	srv.ReadTimeout = 5 * time.Second
	srv.WriteTimeout = 10 * time.Second
	srv.IdleTimeout = 30 * time.Second
	srv.MaxHeaderBytes = maxMetricsHeaderBytes
	return srv
}
