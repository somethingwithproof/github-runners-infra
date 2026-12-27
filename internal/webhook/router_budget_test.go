// SPDX-FileCopyrightText: 2026 Thomas Vincent <thomasvincent@gmail.com>
// SPDX-License-Identifier: MIT

package webhook

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"text/template"
	"time"

	"github.com/thomasvincent/github-runners-infra/internal/budget"
	"github.com/thomasvincent/github-runners-infra/internal/compute"
	gh "github.com/thomasvincent/github-runners-infra/internal/github"
	"github.com/thomasvincent/github-runners-infra/internal/state"
)

type fallbackGitHub struct {
	*fakeGitHub
	regToken string
}

func (f *fallbackGitHub) GenerateRepoRegistrationToken(_ context.Context, _, _ string) (gh.RegistrationToken, error) {
	return gh.RegistrationToken{Token: f.regToken, ExpiresAt: time.Now().Add(time.Hour)}, nil
}

func TestBudgetCircuitBreakerBlocksProvisionButAllowsCleanup(t *testing.T) {
	store := openTestStateStore(t)
	ghClient := &fakeGitHub{}
	comp := &captureCompute{fakeCompute: &fakeCompute{}}
	tracker, err := budget.NewTracker(budget.Config{
		DailyCapUSD:         0.01,
		ReservationDuration: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Pre-consume the budget so new provisioning is blocked.
	if err := tracker.Reserve(budget.Reservation{
		Key: "trusted/private-repo:existing", Repository: "trusted/private-repo", HourlyRateUSD: 0.01,
	}); err != nil {
		t.Fatal(err)
	}

	handler, err := NewHandler(Config{
		WebhookSecret:       []byte(testWebhookSecret),
		GitHubClient:        ghClient,
		ComputeClient:       comp,
		BudgetTracker:       tracker,
		DefaultInstanceSize: "m7i.xlarge",
		Store:               store,
		RequiredLabel:       "self-hosted",
		AllowedLabels:       []string{"self-hosted"},
		AllowedRepositories: []string{"trusted/private-repo"},
		RunnerVersion:       "2.336.0",
		RunnerSHA256:        strings.Repeat("a", 64),
		ChefInstallerSHA256: strings.Repeat("b", 64),
		InstallationID:      42,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	key := "trusted/private-repo:700"
	if _, err := store.Create(ctx, state.Record{
		Key: key, DeliveryID: "del-budget-1", JobID: 700,
		Owner: "trusted", Repository: "private-repo", Labels: []string{"self-hosted"}, Provider: "test",
	}); err != nil {
		t.Fatal(err)
	}
	record, kind, err := store.ClaimNext(ctx, time.Now(), 3)
	if err != nil || record == nil || kind != state.WorkProvision {
		t.Fatalf("ClaimNext = %#v %q %v", record, kind, err)
	}
	handler.provision(ctx, *record)
	if comp.created != 0 {
		t.Fatalf("expected budget cap to block CreateRunner, got %d calls", comp.created)
	}
	if snap := tracker.Snapshot(); snap.BudgetBlockedTotal != 1 {
		t.Fatalf("BudgetBlockedTotal = %d, want 1", snap.BudgetBlockedTotal)
	}
	// The job waits, however often it is blocked, and does not use up attempts.
	for i := range 5 {
		blocked, found, err := store.Get(ctx, key)
		if err != nil || !found {
			t.Fatalf("Get = %t %v", found, err)
		}
		if blocked.Status != state.StatusPending || blocked.Attempts != 0 || !blocked.NextAttemptAt.After(time.Now()) {
			t.Fatalf("after block %d: status %q, attempts %d, next attempt %v", i+1, blocked.Status, blocked.Attempts, blocked.NextAttemptAt)
		}
		if early, _, err := store.ClaimNext(ctx, time.Now(), 3); err != nil || early != nil {
			t.Fatalf("early ClaimNext = %#v %v", early, err)
		}
		again, _, err := store.ClaimNext(ctx, blocked.NextAttemptAt.Add(time.Second), 3)
		if err != nil || again == nil {
			t.Fatalf("ClaimNext after the wait = %#v %v", again, err)
		}
		handler.provision(ctx, *again)
	}
	if comp.created != 0 {
		t.Fatalf("budget cap let %d runners through", comp.created)
	}

	// Cleanup of an existing runner must still succeed even while over cap.
	existingKey := "trusted/private-repo:existing"
	if _, err := store.Create(ctx, state.Record{
		Key: existingKey, DeliveryID: "del-budget-2", JobID: 701,
		Owner: "trusted", Repository: "private-repo", Labels: []string{"self-hosted"}, Provider: "test",
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.ClaimNext(ctx, time.Now(), 3); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkProvisioned(ctx, existingKey, "inst-running", 201, "runner"); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkCompleted(ctx, existingKey); err != nil {
		t.Fatal(err)
	}
	delRecord, delKind, err := store.ClaimNext(ctx, time.Now(), 3)
	if err != nil || delRecord == nil || delKind != state.WorkDelete {
		t.Fatalf("ClaimNext delete = %#v %q %v", delRecord, delKind, err)
	}
	handler.delete(ctx, *delRecord)
	if len(comp.deleted) != 1 || comp.deleted[0] != "inst-running" {
		t.Fatalf("cleanup blocked by budget: deleted=%v", comp.deleted)
	}
}

func TestHandlerPrebakedEgressAndRegistrationTokenFallback(t *testing.T) {
	store := openTestStateStore(t)
	ghClient := &fallbackGitHub{fakeGitHub: &fakeGitHub{}, regToken: "FALLBACK_TOK"}
	comp := &captureCompute{fakeCompute: &fakeCompute{}}

	handler, err := NewHandler(Config{
		WebhookSecret:       []byte(testWebhookSecret),
		GitHubClient:        ghClient,
		ComputeClient:       comp,
		Store:               store,
		RequiredLabel:       "self-hosted",
		AllowedLabels:       []string{"self-hosted", "chef"},
		AllowedRepositories: []string{"trusted/private-repo"},
		RunnerVersion:       "2.336.0",
		RunnerSHA256:        strings.Repeat("a", 64),
		ChefInstallerSHA256: strings.Repeat("b", 64),
		DisableJITConfig:    true,
		PrebakedImage:       true,
		EgressAllowlist:     []string{"api.github.com", "140.82.112.0/20"},
		InstallationID:      42,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	key := "trusted/private-repo:702"
	if _, err := store.Create(ctx, state.Record{
		Key: key, DeliveryID: "del-fb-1", JobID: 702,
		Owner: "trusted", Repository: "private-repo", Labels: []string{"self-hosted", "chef"}, Provider: "test",
	}); err != nil {
		t.Fatal(err)
	}
	record, _, err := store.ClaimNext(ctx, time.Now(), 3)
	if err != nil || record == nil {
		t.Fatalf("ClaimNext = %#v %v", record, err)
	}
	handler.provision(ctx, *record)
	if !comp.lastParams.PrebakedImage || len(comp.lastParams.EgressAllowlist) != 2 {
		t.Fatalf("unexpected prebaked/egress params: %#v", comp.lastParams)
	}
	if comp.lastParams.RunnerRegistrationToken != "FALLBACK_TOK" || comp.lastParams.RunnerRepoURL != "https://github.com/trusted/private-repo" || comp.lastParams.RunnerJITConfig != "" {
		t.Fatalf("unexpected fallback auth params: %#v", comp.lastParams)
	}

	provisioned, _, err := store.Get(ctx, key)
	if err != nil || provisioned.GitHubRunnerID != 0 || provisioned.GitHubRunnerOwned {
		t.Fatalf("unknown registration identity: %#v, %v", provisioned, err)
	}
	if deleted, err := handler.reconcileProviderFoundRunner(ctx, provisioned); err != nil || deleted || ghClient.statusChecks != 0 {
		t.Fatalf("fallback runner liveness: deleted=%v checks=%d err=%v", deleted, ghClient.statusChecks, err)
	}
	tmpl, err := template.ParseFiles("../../cloud-init/runner.yaml.tmpl")
	if err != nil {
		t.Fatal(err)
	}
	rendered, err := compute.RenderCloudInit(tmpl, comp.lastParams)
	if err != nil || !strings.Contains(rendered, "--labels 'self-hosted,chef'") {
		t.Fatalf("missing custom labels, err=%v", err)
	}
	// Verify RenderCloudInit renders prebaked + egress + fallback cleanly.
	if _, err := compute.RenderCloudInit(nil, comp.lastParams); err == nil {
		t.Fatal("expected nil template error")
	}
}

func TestHandlerLabelBasedSpotAndOnDemandPrecedenceWithSizeAndBudget(t *testing.T) {
	cases := []struct {
		name     string
		labels   []string
		wantSpot *bool
		wantSize string
	}{
		{name: "force spot with size", labels: []string{"self-hosted", "large", "spot"}, wantSpot: compute.BoolPtr(true), wantSize: "m7i.2xlarge"},
		{name: "force on-demand with size", labels: []string{"self-hosted", "large", "on-demand"}, wantSpot: compute.BoolPtr(false), wantSize: "m7i.2xlarge"},
		{name: "both labels on-demand wins", labels: []string{"self-hosted", "spot", "on-demand", "large"}, wantSpot: compute.BoolPtr(false), wantSize: "m7i.2xlarge"},
		{name: "neither label uses default", labels: []string{"self-hosted", "large"}, wantSpot: nil, wantSize: "m7i.2xlarge"},
	}
	for idx, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := openTestStateStore(t)
			comp := &captureCompute{fakeCompute: &fakeCompute{}}
			tracker, err := budget.NewTracker(budget.Config{DailyCapUSD: 100, ReservationDuration: time.Hour})
			if err != nil {
				t.Fatal(err)
			}
			handler, err := NewHandler(Config{
				WebhookSecret:       []byte(testWebhookSecret),
				GitHubClient:        &fakeGitHub{},
				ComputeClient:       comp,
				BudgetTracker:       tracker,
				DefaultInstanceSize: "m7i.xlarge",
				DefaultSpot:         true,
				Store:               store,
				RequiredLabel:       "self-hosted",
				AllowedLabels:       []string{"self-hosted", "large", "spot", "on-demand"},
				LabelSizeMap:        map[string]string{"large": "m7i.2xlarge"},
				AllowedRepositories: []string{"trusted/private-repo"},
				RunnerVersion:       "2.336.0",
				RunnerSHA256:        strings.Repeat("a", 64),
				ChefInstallerSHA256: strings.Repeat("b", 64),
				InstallationID:      42,
			})
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			jobID := int64(800 + idx)
			key := jobKey("trusted/private-repo", jobID)
			if _, err := store.Create(ctx, state.Record{
				Key: key, DeliveryID: "del-spot", JobID: jobID,
				Owner: "trusted", Repository: "private-repo", Labels: tc.labels, Provider: "test",
			}); err != nil {
				t.Fatal(err)
			}
			record, _, err := store.ClaimNext(ctx, time.Now(), 3)
			if err != nil || record == nil {
				t.Fatalf("ClaimNext = %#v %v", record, err)
			}
			handler.provision(ctx, *record)
			if comp.lastParams.InstanceSize != tc.wantSize {
				t.Fatalf("InstanceSize = %q, want %q", comp.lastParams.InstanceSize, tc.wantSize)
			}
			if !reflect.DeepEqual(comp.lastParams.Spot, tc.wantSpot) {
				t.Fatalf("Spot = %v, want %v", comp.lastParams.Spot, tc.wantSpot)
			}
		})
	}
}

func openSettlementState(t *testing.T, handler *Handler, storePath, ledgerPath string) (*state.FileStore, *budget.Tracker) {
	t.Helper()
	st, err := state.OpenFileStore(storePath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ledger, err := budget.NewTracker(budget.Config{StatePath: ledgerPath, DailyCapUSD: 10})
	if err != nil {
		t.Fatal(err)
	}
	handler.store, handler.budgetTracker = st, ledger
	return st, ledger
}

func TestDeletedRunnerSettlementRetriesAcrossRestart(t *testing.T) {
	handler, _, githubClient, _ := newTestHandler(t)
	githubClient.jobStates = map[int64]gh.JobStatus{42: gh.JobCompleted}
	ctx := context.Background()
	dir := t.TempDir()
	storePath := filepath.Join(dir, "state.json")
	ledgerPath := filepath.Join(dir, "budget.json")
	store, tracker := openSettlementState(t, handler, storePath, ledgerPath)
	record := reassignedCompletion(t, store)
	if err := tracker.Reserve(budget.Reservation{Key: record.Key, HourlyRateUSD: 1}); err != nil {
		t.Fatal(err)
	}
	backup := ledgerPath + ".saved"
	if err := os.Rename(ledgerPath, backup); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(ledgerPath, 0o700); err != nil {
		t.Fatal(err)
	}
	handler.delete(ctx, record)
	current, _, err := store.Get(ctx, record.Key)
	if err != nil || current.Status != state.StatusCompleted || current.ClaimedWork != "" || !current.NextAttemptAt.After(time.Now()) || tracker.Snapshot().InFlightSpendUSD <= 0 {
		t.Fatalf("failed settlement lost retry: %#v, %v", current, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(ledgerPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(backup, ledgerPath); err != nil {
		t.Fatal(err)
	}
	store, tracker = openSettlementState(t, handler, storePath, ledgerPath)
	next, kind, err := store.ClaimNext(ctx, time.Now().Add(time.Hour), 3)
	if err != nil || next == nil || kind != state.WorkDelete {
		t.Fatalf("settlement retry: %#v %v %v", next, kind, err)
	}
	handler.delete(ctx, *next)
	current, _, err = store.Get(ctx, record.Key)
	costs := tracker.Snapshot()
	if err != nil || current.Status != state.StatusDeleted || costs.InFlightSpendUSD != 0 || costs.DailySpendUSD <= 0 {
		t.Fatalf("retried settlement: %#v, %#v, %v", current, costs, err)
	}
}

// fallbackCompute authorizes a more expensive machine than the first estimate,
// as the multi-cloud router does when it falls back.
type fallbackCompute struct{ *captureCompute }

func (f fallbackCompute) CreateRunner(ctx context.Context, params compute.RunnerParams) (*compute.RunnerInstance, error) {
	if err := params.CheckLaunchBudget("aws", "m7i.16xlarge", false); err != nil {
		return nil, err
	}
	return f.captureCompute.CreateRunner(ctx, params)
}

func TestBudgetBlockDuringFallbackKeepsJobWaiting(t *testing.T) {
	store := openTestStateStore(t)
	comp := &captureCompute{fakeCompute: &fakeCompute{}}
	tracker, err := budget.NewTracker(budget.Config{DailyCapUSD: 1, ReservationDuration: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	handler, err := NewHandler(Config{
		WebhookSecret:       []byte(testWebhookSecret),
		GitHubClient:        &fakeGitHub{},
		ComputeClient:       fallbackCompute{comp},
		BudgetTracker:       tracker,
		DefaultInstanceSize: "m7i.xlarge",
		HourlyRateOverrides: map[string]float64{"aws": 50},
		Store:               store,
		RequiredLabel:       "self-hosted",
		AllowedLabels:       []string{"self-hosted"},
		AllowedRepositories: []string{"trusted/private-repo"},
		RunnerVersion:       "2.336.0",
		RunnerSHA256:        strings.Repeat("a", 64),
		ChefInstallerSHA256: strings.Repeat("b", 64),
		InstallationID:      42,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	key := "trusted/private-repo:703"
	if _, err := store.Create(ctx, state.Record{
		Key: key, DeliveryID: "del-fallback", JobID: 703,
		Owner: "trusted", Repository: "private-repo", Labels: []string{"self-hosted"}, Provider: "test",
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for i := range 5 {
		record, _, err := store.ClaimNext(ctx, now, 3)
		if err != nil || record == nil {
			t.Fatalf("try %d: ClaimNext = %#v %v", i+1, record, err)
		}
		handler.provision(ctx, *record)
		got, found, err := store.Get(ctx, key)
		if err != nil || !found {
			t.Fatalf("Get = %t %v", found, err)
		}
		if got.Status != state.StatusPending || got.Attempts != 0 || got.GitHubRunnerID != 0 || !strings.Contains(got.LastError, "cap") {
			t.Fatalf("try %d: status %q, attempts %d, runner %d, error %q", i+1, got.Status, got.Attempts, got.GitHubRunnerID, got.LastError)
		}
		now = got.NextAttemptAt.Add(time.Second)
	}
	if comp.created != 0 {
		t.Fatalf("budget cap let %d runners through", comp.created)
	}
}

// agePolicyStore records the age limit of a deferred job.
type agePolicyStore struct {
	state.Store
	maxAge time.Duration
}

func (s *agePolicyStore) DeferProvisioningDemand(_ context.Context, _, _ string, _ time.Time, policy state.DeferPolicy) error {
	s.maxAge = policy.MaxAge
	return nil
}

func TestDemandCheckErrorDoesNotEndALongWait(t *testing.T) {
	store := &agePolicyStore{}
	handler := &Handler{store: store, maxAttempts: 5, maxRunnerAge: 4 * time.Hour, notify: make(chan struct{}, 1)}
	handler.deferDemandCheck(context.Background(), state.Record{Key: "trusted/private-repo:704"}, errors.New("unexpected status 502"))
	if store.maxAge != maxQueuedJobAge {
		t.Fatalf("a waiting job is given up after %v, want %v", store.maxAge, maxQueuedJobAge)
	}
}
