// SPDX-FileCopyrightText: 2026 Thomas Vincent <thomasvincent@gmail.com>
// SPDX-License-Identifier: MIT

package webhook

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/thomasvincent/github-runners-infra/internal/budget"
	"github.com/thomasvincent/github-runners-infra/internal/compute"
	gh "github.com/thomasvincent/github-runners-infra/internal/github"
	"github.com/thomasvincent/github-runners-infra/internal/router"
	"github.com/thomasvincent/github-runners-infra/internal/state"
)

const maxBodySize = 1 * 1024 * 1024

var (
	safeNameRegex     = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,99}$`)
	safeRepoNameRegex = regexp.MustCompile(`^(\.github|[a-zA-Z0-9][a-zA-Z0-9._-]{0,99})$`)
	deliveryRegex     = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)
	checksumRegex     = regexp.MustCompile(`^[a-fA-F0-9]{64}$`)
	versionRegex      = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
)

// WorkflowJobEvent contains only the fields used by the controller.
type WorkflowJobEvent struct {
	Action       string      `json:"action"`
	WorkflowJob  WorkflowJob `json:"workflow_job"`
	Repo         RepoInfo    `json:"repository"`
	Installation struct {
		ID int64 `json:"id"`
	} `json:"installation"`
}

type WorkflowJob struct {
	RunID      int64    `json:"run_id"`
	ID         int64    `json:"id"`
	Name       string   `json:"name"`
	Labels     []string `json:"labels"`
	RunnerID   int64    `json:"runner_id"`
	RunnerName string   `json:"runner_name"`
}

type RepoInfo struct {
	FullName string `json:"full_name"`
	Name     string `json:"name"`
	Private  bool   `json:"private"`
	Owner    struct {
		Login string `json:"login"`
	} `json:"owner"`
}

// GitHubClient is the narrow control-plane contract required by the worker.
type GitHubClient interface {
	TrustedWorkflowRun(context.Context, string, string, int64) (bool, error)
	WorkflowJobStatus(context.Context, string, string, int64) (gh.JobStatus, error)
	GenerateRepoJITConfig(context.Context, string, string, string, int64, []string) (gh.JITConfig, error)
	RepoRunnerStatus(context.Context, string, string, int64) (gh.RunnerStatus, error)
	RemoveRepoRunner(context.Context, string, string, int64) error
}

// ComputeClient owns cloud resources. Provider credentials stay behind this
// interface and are never rendered into runner user data.
type ComputeClient = compute.Provider

// instanceAbsenceChecker checks exact IDs independently of mutable tags.
type instanceAbsenceChecker interface {
	RunnerAbsent(context.Context, string) (bool, error)
}

// registrationTokenGenerator is optionally implemented by GitHubClient when
// GITHUB_USE_JIT_CONFIG=false fallback mode is explicitly configured.
type registrationTokenGenerator interface {
	GenerateRepoRegistrationToken(context.Context, string, string) (gh.RegistrationToken, error)
}

// rateEstimator provides an estimated hourly USD rate for budget accounting.
type rateEstimator interface {
	EstimateHourlyRate(sizeOverride string) (providerName, size string, hourlyUSD float64)
}

type spotRateEstimator interface {
	EstimateHourlyRateForMode(sizeOverride string, spot *bool) (providerName, size string, hourlyUSD float64)
}

// Handler authenticates webhooks and drives durable runner lifecycle workers.
type Handler struct {
	orphanCleanups            atomic.Uint64
	webhookSecret             []byte
	githubClient              GitHubClient
	computeClient             ComputeClient
	budgetTracker             *budget.Tracker
	hourlyRateOverrides       map[string]float64
	defaultInstanceSize       string
	defaultSpot               bool
	store                     state.Store
	requiredLabel             string
	allowedLabels             map[string]string
	labelSizeMap              map[string]string
	allowedRepositories       map[string]struct{}
	allowedPublicRepositories map[string]struct{}
	runnerVersion             string
	runnerSHA256              string
	chefInstallerSHA256       string
	runnerGroupID             int64
	maxAttempts               int
	workerCount               int
	pollInterval              time.Duration
	maxRunnerAge              time.Duration
	cancelledRunnerTTL        time.Duration
	registrationTimeout       time.Duration
	livenessSettleWindow      time.Duration
	livenessConfirmations     int
	deadmanShutdownMinutes    int
	disableJITConfig          bool
	prebakedImage             bool
	egressAllowlist           []string
	reaperTimeout             time.Duration
	livenessCheckInterval     time.Duration
	installationID            int64
	provider                  string
	notify                    chan struct{}
	ingestSlots               chan struct{}
	ingestWait                time.Duration
	wg                        sync.WaitGroup
}

// Config holds controller configuration. Repository and label allowlists are
// mandatory so installing the GitHub App does not implicitly grant runner use.
type Config struct {
	WebhookSecret             []byte
	GitHubClient              GitHubClient
	ComputeClient             ComputeClient
	BudgetTracker             *budget.Tracker
	HourlyRateOverrides       map[string]float64
	DefaultInstanceSize       string
	DefaultSpot               bool
	Store                     state.Store
	RequiredLabel             string
	AllowedLabels             []string
	LabelSizeMap              map[string]string
	AllowedRepositories       []string
	AllowedPublicRepositories []string
	RunnerVersion             string
	RunnerSHA256              string
	ChefInstallerSHA256       string
	RunnerGroupID             int64
	WorkerCount               int
	MaxLiveRunners            int
	MaxAttempts               int
	PollInterval              time.Duration
	MaxRunnerAge              time.Duration
	CancelledRunnerTTL        time.Duration
	RegistrationTimeout       time.Duration
	LivenessSettleWindow      time.Duration
	LivenessConfirmations     int
	DeadmanShutdownMinutes    int
	DisableDeadmanShutdown    bool
	DisableJITConfig          bool
	PrebakedImage             bool
	EgressAllowlist           []string
	InstallationID            int64
}

func NewHandler(cfg Config) (*Handler, error) {
	if err := validateHandlerConfig(cfg); err != nil {
		return nil, err
	}
	requiredLabel, allowedLabels, err := normalizeAllowedLabels(cfg.RequiredLabel, cfg.AllowedLabels)
	if err != nil {
		return nil, err
	}
	labelSizeMap, err := normalizeLabelSizeMap(cfg.LabelSizeMap, allowedLabels)
	if err != nil {
		return nil, err
	}
	allowedRepositories, err := normalizeAllowedRepositories(cfg.AllowedRepositories)
	if err != nil {
		return nil, err
	}
	allowedPublicRepositories := make(map[string]struct{}, len(cfg.AllowedPublicRepositories))
	for _, raw := range cfg.AllowedPublicRepositories {
		repository := strings.ToLower(strings.TrimSpace(raw))
		if _, found := allowedRepositories[repository]; !found {
			return nil, fmt.Errorf("public repository %q is outside repository allowlist", raw)
		}
		allowedPublicRepositories[repository] = struct{}{}
	}
	limits, err := resolveHandlerLimits(cfg)
	if err != nil {
		return nil, err
	}
	for _, entry := range cfg.EgressAllowlist {
		if !compute.ValidEgressEntry(entry) {
			return nil, fmt.Errorf("invalid egress allowlist entry %q", entry)
		}
	}
	if err := cfg.Store.SetMaxLiveRunners(limits.maxLiveRunners); err != nil {
		return nil, err
	}

	return &Handler{
		webhookSecret:             append([]byte(nil), cfg.WebhookSecret...),
		githubClient:              cfg.GitHubClient,
		computeClient:             cfg.ComputeClient,
		budgetTracker:             cfg.BudgetTracker,
		hourlyRateOverrides:       cfg.HourlyRateOverrides,
		defaultInstanceSize:       strings.TrimSpace(cfg.DefaultInstanceSize),
		defaultSpot:               cfg.DefaultSpot,
		store:                     cfg.Store,
		requiredLabel:             requiredLabel,
		allowedLabels:             allowedLabels,
		labelSizeMap:              labelSizeMap,
		allowedRepositories:       allowedRepositories,
		allowedPublicRepositories: allowedPublicRepositories,
		runnerVersion:             cfg.RunnerVersion,
		runnerSHA256:              strings.ToLower(cfg.RunnerSHA256),
		chefInstallerSHA256:       strings.ToLower(cfg.ChefInstallerSHA256),
		runnerGroupID:             limits.runnerGroupID,
		maxAttempts:               limits.maxAttempts,
		workerCount:               limits.workerCount,
		pollInterval:              limits.pollInterval,
		maxRunnerAge:              limits.maxRunnerAge,
		cancelledRunnerTTL:        limits.cancelledRunnerTTL,
		registrationTimeout:       limits.registrationTimeout,
		livenessSettleWindow:      limits.livenessSettleWindow,
		livenessConfirmations:     limits.livenessConfirmations,
		deadmanShutdownMinutes:    limits.deadmanShutdownMinutes,
		disableJITConfig:          cfg.DisableJITConfig,
		prebakedImage:             cfg.PrebakedImage,
		egressAllowlist:           append([]string(nil), cfg.EgressAllowlist...),
		reaperTimeout:             max(5*time.Minute, time.Duration(limits.maxLiveRunners+10)*30*time.Second),
		livenessCheckInterval:     5 * time.Minute,
		installationID:            cfg.InstallationID,
		provider:                  cfg.ComputeClient.Provider(),
		notify:                    make(chan struct{}, 1),
		ingestSlots:               make(chan struct{}, 64),
		ingestWait:                3 * time.Second,
	}, nil
}

func validateHandlerConfig(cfg Config) error {
	if len(cfg.WebhookSecret) < 32 {
		return fmt.Errorf("webhook secret must be at least 32 bytes")
	}
	if cfg.GitHubClient == nil || cfg.ComputeClient == nil || cfg.Store == nil {
		return fmt.Errorf("GitHub client, compute client, and state store are required")
	}
	if cfg.InstallationID <= 0 {
		return fmt.Errorf("GitHub App installation ID is required")
	}
	if !versionRegex.MatchString(cfg.RunnerVersion) {
		return fmt.Errorf("runner version must use numeric x.y.z format")
	}
	if !checksumRegex.MatchString(cfg.RunnerSHA256) {
		return fmt.Errorf("runner SHA-256 must be exactly 64 hexadecimal characters")
	}
	if !checksumRegex.MatchString(cfg.ChefInstallerSHA256) {
		return fmt.Errorf("chef installer SHA-256 must be exactly 64 hexadecimal characters")
	}
	return nil
}

func normalizeAllowedLabels(required string, rawLabels []string) (string, map[string]string, error) {
	requiredLabel := strings.ToLower(strings.TrimSpace(required))
	if requiredLabel == "" {
		requiredLabel = "self-hosted"
	}
	allowedLabels := make(map[string]string, len(rawLabels))
	for _, raw := range rawLabels {
		label := strings.TrimSpace(raw)
		if !safeNameRegex.MatchString(label) {
			return "", nil, fmt.Errorf("invalid allowed runner label %q", raw)
		}
		allowedLabels[strings.ToLower(label)] = label
	}
	if _, ok := allowedLabels[requiredLabel]; !ok {
		return "", nil, fmt.Errorf("required label %q must be present in allowed labels", requiredLabel)
	}
	return requiredLabel, allowedLabels, nil
}

func normalizeLabelSizeMap(raw, allowedLabels map[string]string) (map[string]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	normalized := make(map[string]string, len(raw))
	for rawLabel, rawSize := range raw {
		label := strings.TrimSpace(rawLabel)
		size := strings.TrimSpace(rawSize)
		if !compute.ValidLabel(label) {
			return nil, fmt.Errorf("invalid label %q in label size map", rawLabel)
		}
		if !compute.ValidSizeSpec(size) {
			return nil, fmt.Errorf("invalid instance size %q for label %q", rawSize, label)
		}
		key := strings.ToLower(label)
		if _, allowed := allowedLabels[key]; !allowed {
			return nil, fmt.Errorf("label size map key %q is outside ALLOWED_LABELS", rawLabel)
		}
		if _, dup := normalized[key]; dup {
			return nil, fmt.Errorf("duplicate label %q in label size map", rawLabel)
		}
		normalized[key] = size
	}
	return normalized, nil
}

func normalizeAllowedRepositories(rawRepositories []string) (map[string]struct{}, error) {
	allowedRepositories := make(map[string]struct{}, len(rawRepositories))
	for _, raw := range rawRepositories {
		repo := strings.ToLower(strings.TrimSpace(raw))
		if !validRepository(repo) {
			return nil, fmt.Errorf("invalid allowed repository %q", raw)
		}
		allowedRepositories[repo] = struct{}{}
	}
	if len(allowedRepositories) == 0 {
		return nil, fmt.Errorf("at least one allowed repository is required")
	}
	return allowedRepositories, nil
}

type handlerLimits struct {
	workerCount, maxLiveRunners, maxAttempts int
	pollInterval, maxRunnerAge               time.Duration
	cancelledRunnerTTL                       time.Duration
	registrationTimeout                      time.Duration
	livenessSettleWindow                     time.Duration
	livenessConfirmations                    int
	deadmanShutdownMinutes                   int
	runnerGroupID                            int64
}

func resolveHandlerLimits(cfg Config) (handlerLimits, error) {
	limits := handlerLimits{
		workerCount: cfg.WorkerCount, maxLiveRunners: cfg.MaxLiveRunners, maxAttempts: cfg.MaxAttempts,
		pollInterval: cfg.PollInterval, maxRunnerAge: cfg.MaxRunnerAge, cancelledRunnerTTL: cfg.CancelledRunnerTTL,
		registrationTimeout:    cfg.RegistrationTimeout,
		livenessSettleWindow:   cfg.LivenessSettleWindow,
		livenessConfirmations:  cfg.LivenessConfirmations,
		deadmanShutdownMinutes: cfg.DeadmanShutdownMinutes,
		runnerGroupID:          cfg.RunnerGroupID,
	}
	if limits.workerCount <= 0 {
		limits.workerCount = 4
	}
	if limits.maxLiveRunners <= 0 {
		limits.maxLiveRunners = 20
	}
	if limits.maxAttempts <= 0 {
		limits.maxAttempts = 5
	}
	if limits.pollInterval <= 0 {
		limits.pollInterval = time.Second
	}
	if limits.maxRunnerAge <= 0 {
		limits.maxRunnerAge = 6 * time.Hour
	}
	if limits.maxRunnerAge < time.Hour {
		return limits, fmt.Errorf("maximum runner age must be at least one hour")
	}
	if limits.cancelledRunnerTTL <= 0 {
		limits.cancelledRunnerTTL = 5 * time.Minute
	}
	if limits.cancelledRunnerTTL < time.Minute {
		return limits, fmt.Errorf("cancelled runner TTL must be at least one minute")
	}
	if limits.registrationTimeout <= 0 {
		limits.registrationTimeout = 10 * time.Minute
	}
	if limits.registrationTimeout < time.Minute || limits.registrationTimeout > time.Hour {
		return limits, fmt.Errorf("runner registration timeout must be between one minute and one hour")
	}
	if limits.livenessSettleWindow <= 0 {
		limits.livenessSettleWindow = 2 * time.Minute
	}
	if limits.livenessConfirmations <= 0 {
		limits.livenessConfirmations = 3
	}
	deadmanMinutes, err := resolveDeadmanMinutes(cfg)
	if err != nil {
		return limits, err
	}
	limits.deadmanShutdownMinutes = deadmanMinutes
	if limits.runnerGroupID <= 0 {
		limits.runnerGroupID = 1
	}
	return limits, nil
}

func resolveDeadmanMinutes(cfg Config) (int, error) {
	if cfg.DisableDeadmanShutdown {
		return 0, nil
	}
	minutes := cfg.DeadmanShutdownMinutes
	if minutes == 0 {
		return compute.DefaultDeadmanShutdownMinutes, nil
	}
	if minutes < 0 || minutes > compute.MaxDeadmanShutdownMinutes {
		return 0, fmt.Errorf("dead-man shutdown minutes must be between 0 and %d", compute.MaxDeadmanShutdownMinutes)
	}
	return minutes, nil
}

// Start launches durable workers. Pending work is loaded from the store, so a
// process restart does not lose an accepted webhook.
func (h *Handler) Start(ctx context.Context) {
	for i := 0; i < h.workerCount; i++ {
		h.wg.Add(1)
		go h.worker(ctx)
	}
	h.wg.Add(1)
	go h.reaper(ctx)
	h.signal()
}

// Wait blocks until all workers have stopped after their context is canceled.
func (h *Handler) Wait() {
	h.wg.Wait()
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBodySize)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}

	clientIP := r.RemoteAddr
	if !gh.VerifyWebhookSignature(body, r.Header.Get("X-Hub-Signature-256"), h.webhookSecret, clientIP) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Header.Get("X-GitHub-Event") != "workflow_job" {
		writeResponse(w, http.StatusOK, "ignored")
		return
	}
	ingestTimer := time.NewTimer(h.ingestWait)
	defer ingestTimer.Stop()
	select {
	case h.ingestSlots <- struct{}{}:
		defer func() { <-h.ingestSlots }()
	case <-ingestTimer.C:
		http.Error(w, "webhook ingest busy; retry later", http.StatusServiceUnavailable)
		return
	}

	var event WorkflowJobEvent
	if err := json.Unmarshal(body, &event); err != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	if event.Installation.ID != h.installationID {
		log.Printf("SECURITY: rejected GitHub App installation %d", event.Installation.ID)
		http.Error(w, "installation not authorized", http.StatusForbidden)
		return
	}
	repository, targeted, err := h.validateRepository(event.Repo)
	if err != nil {
		log.Printf("SECURITY: rejected workflow job %d: %v", event.WorkflowJob.ID, err)
		http.Error(w, "repository not authorized", http.StatusForbidden)
		return
	}
	if !targeted {
		writeResponse(w, http.StatusOK, "ignored")
		return
	}
	if event.WorkflowJob.ID <= 0 {
		http.Error(w, "invalid workflow job ID", http.StatusBadRequest)
		return
	}
	key := jobKey(repository, event.WorkflowJob.ID)

	switch event.Action {
	case "queued":
		labels, targeted, err := h.authorizeLabels(event.WorkflowJob.Labels)
		if !targeted {
			writeResponse(w, http.StatusOK, "ignored")
			return
		}
		if err != nil {
			log.Printf("SECURITY: rejected labels for %s job %d: %v", repository, event.WorkflowJob.ID, err)
			http.Error(w, "runner labels not authorized", http.StatusForbidden)
			return
		}
		if !event.Repo.Private || len(h.allowedPublicRepositories) > 0 {
			trusted, err := h.githubClient.TrustedWorkflowRun(r.Context(), event.Repo.Owner.Login, event.Repo.Name, event.WorkflowJob.RunID)
			if err != nil {
				log.Printf("WARN: public workflow verification failed for %s run %d: %v", repository, event.WorkflowJob.RunID, err)
				http.Error(w, "workflow verification unavailable", http.StatusServiceUnavailable)
				return
			}
			if !trusted {
				http.Error(w, "workflow event not authorized", http.StatusForbidden)
				return
			}
		}
		h.handleQueued(w, r, event, repository, key, labels)
	case "completed":
		_, targeted, err := h.authorizeLabels(event.WorkflowJob.Labels)
		if !targeted {
			writeResponse(w, http.StatusOK, "ignored")
			return
		}
		if err != nil {
			log.Printf("SECURITY: rejected labels for %s job %d: %v", repository, event.WorkflowJob.ID, err)
			http.Error(w, "runner labels not authorized", http.StatusForbidden)
			return
		}
		if _, found, getErr := h.store.Get(r.Context(), key); getErr != nil {
			http.Error(w, "state unavailable", http.StatusServiceUnavailable)
			return
		} else if !found {
			owned, ownershipErr := h.store.OwnsRunner(r.Context(), event.Repo.Owner.Login, event.Repo.Name, event.WorkflowJob.RunnerID)
			if ownershipErr != nil {
				http.Error(w, "state unavailable", http.StatusServiceUnavailable)
				return
			}
			if !owned && !looksLikeEphemeralRunnerName(event.WorkflowJob.RunnerName) {
				writeResponse(w, http.StatusOK, "ignored")
				return
			}
		}
		if err := h.store.RecordCompletion(r.Context(), state.Record{
			Key: key, JobID: event.WorkflowJob.ID, Owner: event.Repo.Owner.Login,
			Repository: event.Repo.Name, Provider: h.provider,
			GitHubRunnerID: event.WorkflowJob.RunnerID, RunnerName: event.WorkflowJob.RunnerName,
			ReassignedRunID: event.WorkflowJob.RunID,
			NextAttemptAt:   time.Now().UTC().Add(h.cancelledRunnerTTL),
		}); err != nil {
			http.Error(w, "state unavailable", http.StatusServiceUnavailable)
			return
		}
		h.signal()
		writeResponse(w, http.StatusAccepted, "completion recorded")
	default:
		writeResponse(w, http.StatusOK, "ignored")
	}
}

func (h *Handler) handleQueued(w http.ResponseWriter, r *http.Request, event WorkflowJobEvent, repository, key string, labels []string) {
	deliveryID := r.Header.Get("X-GitHub-Delivery")
	if !deliveryRegex.MatchString(deliveryID) {
		http.Error(w, "missing or invalid delivery ID", http.StatusBadRequest)
		return
	}
	created, err := h.store.Create(r.Context(), state.Record{
		Key:        key,
		DeliveryID: deliveryID,
		JobID:      event.WorkflowJob.ID,
		Owner:      event.Repo.Owner.Login,
		Repository: event.Repo.Name,
		Labels:     labels,
		Provider:   h.provider,
	})
	if err != nil {
		log.Printf("ERROR: persist job %s: %v", key, err)
		http.Error(w, "state unavailable", http.StatusServiceUnavailable)
		return
	}
	if !created {
		writeResponse(w, http.StatusOK, "duplicate")
		return
	}
	h.signal()
	writeResponse(w, http.StatusAccepted, "queued")
}

func (h *Handler) worker(ctx context.Context) {
	defer h.wg.Done()
	ticker := time.NewTicker(h.pollInterval)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			return
		}
		record, kind, err := h.store.ClaimNext(ctx, time.Now(), h.maxAttempts)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Printf("ERROR: claim runner work: %v", err)
		} else if record != nil {
			if ctx.Err() != nil {
				if releaseErr := h.store.ReleaseClaim(context.WithoutCancel(ctx), record.Key, kind); releaseErr != nil {
					log.Printf("ERROR: release unstarted %s claim for %s: %v", kind, record.Key, releaseErr)
				}
				return
			}
			h.process(ctx, *record, kind)
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-h.notify:
		case <-ticker.C:
		}
	}
}

func (h *Handler) reaper(ctx context.Context) {
	defer h.wg.Done()
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		if err := h.reapOnce(ctx); err != nil && ctx.Err() == nil {
			log.Printf("ERROR: reconcile expired runners: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (h *Handler) reapOnce(ctx context.Context) error {
	reapCtx, cancel := context.WithTimeout(ctx, h.reaperTimeout)
	defer cancel()
	return h.expireRunners(reapCtx)
}

func (h *Handler) expireRunners(ctx context.Context) error {
	var reconciliationErrors []error
	cutoff := time.Now().Add(-h.maxRunnerAge)
	if _, err := h.store.PruneDeleted(ctx); err != nil {
		reconciliationErrors = append(reconciliationErrors, fmt.Errorf("prune deleted lifecycle records: %w", err))
	}
	reconciliationErrors = append(reconciliationErrors, h.reconcileLiveness(ctx, cutoff)...)
	reconciliationErrors = append(reconciliationErrors, h.expireAged(ctx, cutoff)...)
	return errors.Join(reconciliationErrors...)
}

func (h *Handler) reconcileLiveness(ctx context.Context, cutoff time.Time) []error {
	var reconciliationErrors []error
	reconciliationErrors = append(reconciliationErrors, h.reconcileOrphanedInstances(ctx)...)
	reconciliationErrors = append(reconciliationErrors, h.reconcileOrphanedGitHubRunners(ctx)...)
	_, confirmsAbsence := h.computeClient.(instanceAbsenceChecker)
	var eligibleOrphans map[string]string
	var eligibleErr error
	if !confirmsAbsence {
		eligibleOrphans, eligibleErr = h.snapshotSweptOrphanCandidates(ctx, cutoff)
		if eligibleErr != nil {
			reconciliationErrors = append(reconciliationErrors, fmt.Errorf("snapshot orphaned provider instances: %w", eligibleErr))
		}
	}
	knownInstances, err := h.store.KnownInstanceIDs(ctx)
	if err != nil {
		reconciliationErrors = append(reconciliationErrors, fmt.Errorf("list known provider instances: %w", err))
	} else if deleted, sweepErr := h.sweepOrphans(ctx, knownInstances, cutoff); sweepErr != nil {
		reconciliationErrors = append(reconciliationErrors, fmt.Errorf("sweep orphaned provider instances: %w", sweepErr))
	} else {
		if deleted != 0 {
			log.Printf("WARN: reclaimed %d controller-owned provider resources absent from durable state", deleted)
		}
		// Providers with exact-ID absence checks release orphan slots only via
		// reconcileOrphanedInstances; tag-based sweeps cannot prove absence of
		// an instance whose ownership tags were stripped.
		if !confirmsAbsence && eligibleErr == nil {
			if released, releaseErr := h.store.ReleaseSweptOrphans(ctx, h.provider, cutoff, knownInstances, eligibleOrphans, h.budgetTracker.Settle); releaseErr != nil {
				reconciliationErrors = append(reconciliationErrors, fmt.Errorf("release swept orphan admission: %w", releaseErr))
			} else if released != 0 {
				log.Printf("WARN: released %d swept orphan records from fleet admission", released)
			}
		}
	}
	reconciliationErrors = append(reconciliationErrors, h.reconcileProvisionedRunners(ctx)...)
	return reconciliationErrors
}

// OrphanCleanups counts provider resources reclaimed by sweeps since startup.
func (h *Handler) OrphanCleanups() uint64 { return h.orphanCleanups.Load() }

func (h *Handler) sweepOrphans(ctx context.Context, known map[string]struct{}, cutoff time.Time) (int, error) {
	deleted, err := h.computeClient.SweepOrphanedRunners(ctx, known, cutoff)
	if deleted > 0 {
		h.orphanCleanups.Add(uint64(deleted))
	}
	return deleted, err
}

func (h *Handler) snapshotSweptOrphanCandidates(ctx context.Context, cutoff time.Time) (map[string]string, error) {
	orphans, err := h.store.ListOrphaned(ctx)
	if err != nil {
		return nil, err
	}
	eligible := make(map[string]string, len(orphans))
	for _, record := range orphans {
		created := record.ProvisionedAt
		if created.IsZero() {
			created = record.CreatedAt
		}
		if record.Provider == h.provider && record.InstanceID != "" && created.Before(cutoff) {
			eligible[record.Key] = record.InstanceID
		}
	}
	return eligible, nil
}

func (h *Handler) expireAged(ctx context.Context, cutoff time.Time) []error {
	var expirationErrors []error
	records, err := h.store.ListExpired(ctx, cutoff)
	if err != nil {
		return []error{err}
	}
	for _, record := range records {
		if err := h.expireRunner(ctx, record); err != nil {
			expirationErrors = append(expirationErrors, err)
		}
	}
	if len(records) != 0 {
		h.signal()
	}
	return expirationErrors
}

// Providers may support checking an exact instance ID without mutating it.
// A tag-based lookup cannot prove an orphan absent after ownership tags change.
func (h *Handler) reconcileOrphanedInstances(ctx context.Context) []error {
	checker, ok := h.computeClient.(instanceAbsenceChecker)
	if !ok {
		return nil
	}
	records, err := h.store.ListOrphaned(ctx)
	if err != nil {
		return []error{fmt.Errorf("list orphaned provider instances: %w", err)}
	}
	var reconciliationErrors []error
	for _, record := range records {
		if record.Provider != h.provider || record.InstanceID == "" {
			continue
		}
		absent, err := checker.RunnerAbsent(ctx, record.InstanceID)
		if err != nil {
			reconciliationErrors = append(reconciliationErrors, err)
			continue
		}
		if !absent {
			continue
		}
		if err := h.budgetTracker.Settle(record.Key); err != nil {
			reconciliationErrors = append(reconciliationErrors, fmt.Errorf("settle absent orphan %s: %w", record.Key, err))
			continue
		}
		if err := h.store.ReleaseAbsentOrphan(context.WithoutCancel(ctx), record.Key, record.InstanceID); err != nil {
			reconciliationErrors = append(reconciliationErrors, fmt.Errorf("release absent orphan %s: %w", record.Key, err))
			continue
		}
		log.Printf("Released fleet reservation for verified absent runner instance %s (%s)", record.InstanceID, record.Key)
		h.signal()
	}
	return reconciliationErrors
}

func (h *Handler) reconcileOrphanedGitHubRunners(ctx context.Context) []error {
	records, err := h.store.ListOrphaned(ctx)
	if err != nil {
		return []error{fmt.Errorf("list orphaned GitHub runners: %w", err)}
	}
	var reconciliationErrors []error
	for _, record := range records {
		if record.GitHubRunnerID == 0 || !record.GitHubRunnerOwned ||
			(!record.NextAttemptAt.IsZero() && record.NextAttemptAt.After(time.Now())) {
			continue
		}
		if err := h.githubClient.RemoveRepoRunner(ctx, record.Owner, record.Repository, record.GitHubRunnerID); err != nil {
			retryAt, rateLimited := gh.RateLimitReset(err)
			if rateLimited {
				retryAt = clampThrottleRetryAt(retryAt)
			} else {
				retryAt = time.Now().Add(retryDelay(record.ReconcileFailures + 1))
			}
			if stateErr := h.store.DeferOrphanCleanup(context.WithoutCancel(ctx), record.Key, err.Error(), retryAt, rateLimited); stateErr != nil {
				err = errors.Join(err, fmt.Errorf("persist orphan GitHub cleanup backoff: %w", stateErr))
			}
			reconciliationErrors = append(reconciliationErrors, err)
			continue
		}
		if err := h.store.ClearJIT(context.WithoutCancel(ctx), record.Key, record.Guard()); err != nil {
			reconciliationErrors = append(reconciliationErrors, fmt.Errorf("clear orphaned GitHub runner %d: %w", record.GitHubRunnerID, err))
		}
	}
	return reconciliationErrors
}

func (h *Handler) reconcileProvisionedRunners(ctx context.Context) []error {
	var reconciliationErrors []error
	provisioned, err := h.store.ListProvisioned(ctx)
	if err != nil {
		return []error{fmt.Errorf("list provisioned runners: %w", err)}
	}
	lookup := compute.ReconciliationLookup(h.computeClient)
	for _, record := range provisioned {
		if record.Provider != h.provider {
			continue
		}
		requeued, err := h.reconcileProvisionedRunner(ctx, record, lookup)
		if err != nil {
			reconciliationErrors = append(reconciliationErrors, err)
			continue
		}
		if requeued {
			log.Printf("WARN: runner %s failed reconciliation; queued a replacement", record.Key)
			h.signal()
		}
	}
	return reconciliationErrors
}

func (h *Handler) reconcileProvisionedRunner(ctx context.Context, record state.Record, lookup compute.RunnerLookup) (bool, error) {
	if !record.NextAttemptAt.IsZero() && record.NextAttemptAt.After(time.Now()) {
		return false, nil
	}
	if !record.RegisteredAt.IsZero() && time.Since(record.ReconciledAt) < h.livenessCheckInterval {
		return false, nil
	}
	_, found, err := lookup(ctx, record.Key)
	if err != nil {
		if errors.Is(err, compute.ErrDuplicateInstances) {
			return h.reconcileDuplicateRunners(ctx, record)
		}
		wrapped := fmt.Errorf("check runner liveness for %s: %w", record.Key, err)
		return false, h.deferReconciliation(ctx, record, wrapped)
	}
	if found {
		return h.reconcileProviderFoundRunner(ctx, record)
	}
	return h.reconcileProviderMissingRunner(ctx, record)
}

func (h *Handler) reconcileProviderFoundRunner(ctx context.Context, record state.Record) (bool, error) {
	jobStatus := gh.JobCompleted
	if !record.JobCompleted {
		var err error
		jobStatus, err = h.githubClient.WorkflowJobStatus(ctx, record.Owner, record.Repository, record.JobID)
		if err != nil {
			return false, h.deferReconciliation(ctx, record, fmt.Errorf("check original workflow job: %w", err))
		}
	}
	if jobStatus == gh.JobCompleted {
		// GitHub may have assigned the original job to another JIT runner.
		// Deregister before scheduling deletion: GitHub rejects a busy runner,
		// protecting any different job subsequently assigned to this instance.
		if err := h.removeIdleJIT(ctx, record); err != nil {
			return false, h.deferReconciliation(ctx, record, err)
		}
		return false, h.store.ScheduleDeletion(ctx, record.Key, record.Guard())
	}
	if record.MissingChecks != 0 {
		if err := h.store.ClearProviderMissing(ctx, record.Key, record.Guard()); err != nil {
			return false, fmt.Errorf("clear provider-missing observations for %s: %w", record.Key, err)
		}
	}
	if record.GitHubRunnerID == 0 {
		return false, nil
	}
	runnerStatus, err := h.githubClient.RepoRunnerStatus(ctx, record.Owner, record.Repository, record.GitHubRunnerID)
	if err != nil {
		wrapped := fmt.Errorf("check GitHub registration for %s: %w", record.Key, err)
		return false, h.deferReconciliation(ctx, record, wrapped)
	}
	if runnerStatus == gh.RunnerMissing {
		return h.reconcileGitHubMissingRunner(ctx, record)
	}
	if err := h.store.ClearRunnerMissing(ctx, record.Key, record.Guard()); err != nil {
		return false, fmt.Errorf("clear successful reconciliation for %s: %w", record.Key, err)
	}
	if runnerStatus == gh.RunnerOffline && record.RegisteredAt.IsZero() && time.Since(record.ProvisionedAt) >= h.registrationTimeout {
		return h.requeueUnregisteredRunner(ctx, record)
	}
	if runnerStatus != gh.RunnerOnline || !record.RegisteredAt.IsZero() {
		return false, nil
	}
	return false, wrapRecordSeenError(record.Key, h.store.RecordRunnerSeen(ctx, record.Key, record.Guard()))
}

func (h *Handler) reconcileGitHubMissingRunner(ctx context.Context, record state.Record) (bool, error) {
	confirmed, err := h.store.ObserveGitHubRunnerMissing(ctx, record.Key, record.Guard(), time.Now(), h.livenessSettleWindow, h.livenessConfirmations)
	if err != nil || !confirmed {
		return false, wrapMissingObservationError(record.Key, err)
	}
	if record.RegisteredAt.IsZero() && time.Since(record.ProvisionedAt) < h.registrationTimeout {
		// GitHub's runner lookup can be eventually consistent while a JIT runner
		// boots. Preserve both identities until the full startup grace expires.
		return false, nil
	}
	if err := h.store.ScheduleDeletion(ctx, record.Key, record.Guard()); err != nil {
		return false, fmt.Errorf("schedule confirmed-missing GitHub runner %s for deletion: %w", record.Key, err)
	}
	return true, nil
}

func (h *Handler) reconcileProviderMissingRunner(ctx context.Context, record state.Record) (bool, error) {
	if record.GitHubMissingChecks != 0 {
		if err := h.store.ClearGitHubMissing(ctx, record.Key, record.Guard()); err != nil {
			return false, fmt.Errorf("clear GitHub-missing observations for %s: %w", record.Key, err)
		}
	}
	confirmed, err := h.store.ObserveRunnerMissing(ctx, record.Key, record.Guard(), time.Now(), h.livenessSettleWindow, h.livenessConfirmations)
	if err != nil || !confirmed {
		return false, wrapMissingObservationError(record.Key, err)
	}
	if record.GitHubRunnerID != 0 && record.GitHubRunnerOwned {
		if err := h.githubClient.RemoveRepoRunner(ctx, record.Owner, record.Repository, record.GitHubRunnerID); err != nil {
			wrapped := fmt.Errorf("remove missing instance JIT runner %d: %w", record.GitHubRunnerID, err)
			return false, h.deferReconciliation(ctx, record, wrapped)
		}
	}
	requeued, err := h.store.RequeueMissingRunner(ctx, record.Key, record.Guard(), h.maxAttempts)
	if err != nil {
		return false, fmt.Errorf("requeue missing runner %s: %w", record.Key, err)
	}
	return requeued, nil
}

func (h *Handler) reconcileDuplicateRunners(ctx context.Context, record state.Record) (bool, error) {
	if err := h.computeClient.CleanupRunner(ctx, record.Key); err != nil {
		return false, fmt.Errorf("clean up duplicate runners for %s: %w", record.Key, err)
	}
	if record.GitHubRunnerID != 0 && record.GitHubRunnerOwned {
		if err := h.githubClient.RemoveRepoRunner(ctx, record.Owner, record.Repository, record.GitHubRunnerID); err != nil {
			wrapped := fmt.Errorf("remove duplicate-instance JIT runner %d: %w", record.GitHubRunnerID, err)
			return false, h.deferReconciliation(ctx, record, wrapped)
		}
	}
	requeued, err := h.store.RequeueMissingRunner(ctx, record.Key, record.Guard(), h.maxAttempts)
	if err != nil {
		return false, fmt.Errorf("requeue duplicate runners for %s: %w", record.Key, err)
	}
	return requeued, nil
}

func (h *Handler) requeueUnregisteredRunner(ctx context.Context, record state.Record) (bool, error) {
	if record.GitHubRunnerID != 0 && record.GitHubRunnerOwned {
		if err := h.githubClient.RemoveRepoRunner(ctx, record.Owner, record.Repository, record.GitHubRunnerID); err != nil {
			wrapped := fmt.Errorf("remove unregistered JIT runner %d: %w", record.GitHubRunnerID, err)
			return false, h.deferReconciliation(ctx, record, wrapped)
		}
	}
	if err := h.computeClient.DeleteRunner(ctx, record.InstanceID, record.Key); err != nil {
		return false, fmt.Errorf("delete unregistered runner %s: %w", record.InstanceID, err)
	}
	requeued, err := h.store.RequeueMissingRunner(ctx, record.Key, record.Guard(), h.maxAttempts)
	if err != nil {
		return false, fmt.Errorf("requeue unregistered runner %s: %w", record.Key, err)
	}
	return requeued, nil
}

func wrapRecordSeenError(key string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("record runner seen for %s: %w", key, err)
}

func wrapMissingObservationError(key string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("record missing runner %s: %w", key, err)
}

func (h *Handler) expireRunner(ctx context.Context, record state.Record) error {
	if record.Provider != h.provider {
		err := fmt.Errorf("cannot expire runner %s owned by provider %q with configured provider %q", record.Key, record.Provider, h.provider)
		log.Printf("ERROR: %v", err)
		if stateErr := h.markOrphaned(ctx, record, err, state.WorkDelete); stateErr != nil {
			return errors.Join(err, fmt.Errorf("persist provider-mismatch orphan: %w", stateErr))
		}
		return err
	}
	if record.InstanceID == "" {
		return h.deleteUntrackedExpiredRunner(ctx, record)
	}
	if err := h.prepareDeferredDeletion(ctx, record); err != nil {
		return h.deferReconciliation(ctx, record, err)
	}
	log.Printf("WARN: runner %s exceeded maximum lifetime; scheduling owned instance %s for deletion", record.Key, record.InstanceID)
	return h.store.ScheduleDeletion(ctx, record.Key, record.Guard())
}

func (h *Handler) deferReconciliation(ctx context.Context, record state.Record, cause error) error {
	retryAt, rateLimited := gh.RateLimitReset(cause)
	if rateLimited {
		retryAt = clampThrottleRetryAt(retryAt)
	} else {
		retryAt = time.Now().Add(retryDelay(record.ReconcileFailures + 1))
	}
	countFailure := !rateLimited && gh.PersistentClientError(cause)
	policy := state.DeferPolicy{
		MaxAttempts:   h.maxAttempts,
		CountFailure:  countFailure,
		CountThrottle: rateLimited,
	}
	if err := h.store.DeferReconciliation(
		context.WithoutCancel(ctx), record.Key, record.Guard(), cause.Error(), retryAt, policy,
	); err != nil {
		return errors.Join(cause, fmt.Errorf("persist reconciliation backoff for %s: %w", record.Key, err))
	}
	return cause
}

func (h *Handler) markOrphaned(ctx context.Context, record state.Record, cause error, failedWork state.WorkKind) error {
	persistCtx := context.WithoutCancel(ctx)
	var cleanupErr error
	if record.GitHubRunnerID != 0 && record.GitHubRunnerOwned {
		removeCtx, cancel := context.WithTimeout(persistCtx, 30*time.Second)
		removeErr := h.githubClient.RemoveRepoRunner(removeCtx, record.Owner, record.Repository, record.GitHubRunnerID)
		cancel()
		if removeErr != nil {
			cleanupErr = fmt.Errorf("deregister orphaned GitHub runner %d: %w", record.GitHubRunnerID, removeErr)
		} else if clearErr := h.store.ClearJIT(persistCtx, record.Key, record.Guard()); clearErr != nil {
			cleanupErr = fmt.Errorf("clear orphaned GitHub runner identity: %w", clearErr)
		}
	}
	orphanCause := errors.Join(cause, cleanupErr)
	if err := h.store.MarkOrphaned(persistCtx, record.Key, orphanCause.Error(), failedWork); err != nil {
		return errors.Join(orphanCause, fmt.Errorf("persist orphaned runner %s: %w", record.Key, err))
	}
	return cleanupErr
}

func (h *Handler) deleteUntrackedExpiredRunner(ctx context.Context, record state.Record) error {
	attempt, ready, err := h.store.BeginCleanupAttempt(ctx, record.Key, h.maxAttempts)
	if err != nil || !ready {
		return err
	}
	if record.GitHubRunnerID != 0 && record.GitHubRunnerOwned {
		if err := h.githubClient.RemoveRepoRunner(ctx, record.Owner, record.Repository, record.GitHubRunnerID); err != nil {
			return h.untrackedCleanupFailed(ctx, record, attempt, fmt.Errorf("remove expired JIT runner %d: %w", record.GitHubRunnerID, err))
		}
	}
	if err := h.computeClient.CleanupRunner(ctx, record.Key); err != nil {
		return h.untrackedCleanupFailed(ctx, record, attempt, fmt.Errorf("clean up untracked provider resources for %s: %w", record.Key, err))
	}
	if err := h.budgetTracker.Settle(record.Key); err != nil {
		deferErr := h.store.DeferRateLimitedCleanup(context.WithoutCancel(ctx), record.Key, err.Error(), time.Now().Add(retryDelay(attempt)), h.maxAttempts, false)
		return errors.Join(fmt.Errorf("settle cleaned up runner %s: %w", record.Key, err), deferErr)
	}
	return h.store.MarkDeleted(ctx, record.Key)
}

func (h *Handler) untrackedCleanupFailed(ctx context.Context, record state.Record, attempt int, cleanupErr error) error {
	if errors.Is(cleanupErr, compute.ErrOwnershipMismatch) {
		if err := h.markOrphaned(ctx, record, cleanupErr, state.WorkDelete); err != nil {
			return errors.Join(cleanupErr, fmt.Errorf("persist orphaned cleanup state: %w", err))
		}
		return cleanupErr
	}
	if resetAt, rateLimited := gh.RateLimitReset(cleanupErr); rateLimited {
		if err := h.store.DeferRateLimitedCleanup(context.WithoutCancel(ctx), record.Key, cleanupErr.Error(), clampThrottleRetryAt(resetAt), h.maxAttempts, true); err != nil {
			return errors.Join(cleanupErr, fmt.Errorf("persist rate-limited cleanup backoff: %w", err))
		}
		return cleanupErr
	}
	if errors.Is(cleanupErr, context.Canceled) || errors.Is(cleanupErr, context.DeadlineExceeded) || ctx.Err() != nil {
		retryAt := time.Now().Add(time.Minute)
		if err := h.store.DeferRateLimitedCleanup(context.WithoutCancel(ctx), record.Key, cleanupErr.Error(), retryAt, h.maxAttempts, false); err != nil {
			return errors.Join(cleanupErr, fmt.Errorf("persist controller-timeout cleanup backoff: %w", err))
		}
		return cleanupErr
	}
	retryAt := time.Now().Add(retryDelay(attempt))
	if err := h.store.MarkDeleteFailed(ctx, record.Key, cleanupErr.Error(), retryAt, h.maxAttempts); err != nil {
		return errors.Join(cleanupErr, fmt.Errorf("persist cleanup failure: %w", err))
	}
	return cleanupErr
}

func (h *Handler) prepareDeferredDeletion(ctx context.Context, record state.Record) error {
	if !record.DeferDeletion || record.GitHubRunnerID == 0 || !record.GitHubRunnerOwned {
		return nil
	}
	if err := h.githubClient.RemoveRepoRunner(ctx, record.Owner, record.Repository, record.GitHubRunnerID); err != nil {
		return fmt.Errorf("deregister deferred-cancellation runner %d: %w", record.GitHubRunnerID, err)
	}
	if err := h.store.ClearJIT(ctx, record.Key, record.Guard()); err != nil {
		return fmt.Errorf("clear deferred-cancellation runner %d: %w", record.GitHubRunnerID, err)
	}
	return nil
}

func (h *Handler) process(parent context.Context, record state.Record, kind state.WorkKind) {
	persistCtx := context.WithoutCancel(parent)
	if parent.Err() != nil {
		if err := h.store.ReleaseClaim(persistCtx, record.Key, kind); err != nil {
			log.Printf("ERROR: release canceled %s claim for %s: %v", kind, record.Key, err)
		}
		return
	}
	if record.Provider != h.provider {
		err := fmt.Errorf("state record belongs to provider %q, controller is configured for %q", record.Provider, h.provider)
		if stateErr := h.markOrphaned(persistCtx, record, err, kind); stateErr != nil {
			log.Printf("ERROR: persist provider mismatch for %s: %v", record.Key, stateErr)
		}
		return
	}
	ctx, cancel := context.WithTimeout(parent, 5*time.Minute)
	defer cancel()
	switch kind {
	case state.WorkProvision:
		h.provision(ctx, record)
	case state.WorkDelete:
		h.delete(ctx, record)
	}
}

func (h *Handler) provision(ctx context.Context, record state.Record) {
	runnerName := runnerName(record.Repository, record.JobID)
	existing, found, err := h.computeClient.FindRunner(ctx, record.Key)
	if err != nil {
		h.provisionFailed(ctx, record, fmt.Errorf("reconcile runner instance: %w", err))
		return
	}
	if found {
		if record.GitHubRunnerID == 0 && !h.disableJITConfig {
			if deleteErr := h.computeClient.DeleteRunner(ctx, existing.ID, record.Key); deleteErr != nil {
				h.provisionFailed(ctx, record, fmt.Errorf("delete runner with missing JIT identity: %w", deleteErr))
				return
			}
			h.provisionFailed(ctx, record, fmt.Errorf("removed runner with missing JIT identity"))
			return
		}
		if err := h.store.MarkProvisioned(context.WithoutCancel(ctx), record.Key, existing.ID, record.GitHubRunnerID, existing.Name); err != nil {
			log.Printf("ERROR: persist reconciled runner %s: %v", record.Key, err)
			h.provisionFailed(ctx, record, fmt.Errorf("persist reconciled runner: %w", err))
		}
		h.signal()
		return
	}
	if !h.requireQueuedJob(ctx, record) {
		return
	}
	if record.GitHubRunnerID != 0 && record.GitHubRunnerOwned {
		if err := h.githubClient.RemoveRepoRunner(ctx, record.Owner, record.Repository, record.GitHubRunnerID); err != nil {
			h.provisionFailed(ctx, record, fmt.Errorf("remove stale JIT runner %d: %w", record.GitHubRunnerID, err))
			return
		}
		if err := h.store.ClearJIT(context.WithoutCancel(ctx), record.Key, record.Guard()); err != nil {
			h.provisionFailed(ctx, record, fmt.Errorf("clear stale JIT runner state: %w", err))
			return
		}
		record.GitHubRunnerID = 0
		record.GitHubRunnerOwned = false
	}
	persistCtx := context.WithoutCancel(ctx)
	jit, regToken, ok := h.acquireRunnerBootstrapAuth(ctx, persistCtx, &record, runnerName)
	if !ok {
		return
	}
	// A different online runner may have taken this job during JIT creation.
	if !h.requireQueuedJob(ctx, record) {
		return
	}

	resolvedSize := compute.ResolveInstanceSize(record.Labels, h.requiredLabel, h.labelSizeMap)
	spotPref := compute.ResolveSpotPreference(record.Labels)
	if !h.reserveBudget(ctx, record, resolvedSize, spotPref) {
		return
	}

	params := compute.RunnerParams{
		JobKey:                  record.Key,
		ProvisionEpoch:          record.ProvisionEpoch,
		RunnerName:              runnerName,
		RunnerJITConfig:         jit.EncodedConfig,
		RunnerRegistrationToken: regToken,
		RunnerVersion:           h.runnerVersion,
		RunnerSHA256:            h.runnerSHA256,
		ChefInstallerSHA256:     h.chefInstallerSHA256,
		InstanceSize:            resolvedSize,
		DeadmanShutdownMinutes:  h.deadmanShutdownMinutes,
		PrebakedImage:           h.prebakedImage,
		EgressAllowlist:         h.egressAllowlist,
		Spot:                    spotPref,
	}
	if h.budgetTracker.Enabled() {
		params.AuthorizeLaunch = func(provider, size string, spot bool) error {
			return h.budgetTracker.Reserve(budget.Reservation{
				Key: record.Key, Repository: record.Owner + "/" + record.Repository,
				Provider: provider, Size: size, Spot: spot,
				HourlyRateUSD: router.HourlyRateForMode(provider, size, spot, h.hourlyRateOverrides),
			})
		}
	}
	if regToken != "" {
		params.RegistrationLabels = record.Labels
		params.RunnerRepoURL = fmt.Sprintf("https://github.com/%s/%s", record.Owner, record.Repository)
	}
	instance, err := h.computeClient.CreateRunner(ctx, params)
	if err != nil {
		if !errors.Is(err, compute.ErrCreateOutcomeUnknown) {
			h.budgetTracker.Cancel(record.Key)
		}
		h.provisionFailed(ctx, record, fmt.Errorf("create runner instance: %w", err))
		return
	}
	if err := h.store.MarkProvisioned(persistCtx, record.Key, instance.ID, jit.RunnerID, runnerName); err != nil {
		log.Printf("ERROR: persist provisioned runner %s: %v", record.Key, err)
		h.provisionFailed(ctx, record, fmt.Errorf("persist provisioned runner: %w", err))
		return
	}
	log.Printf("Provisioned runner %s (instance %s) for %s/%s job %d", runnerName, instance.ID, record.Owner, record.Repository, record.JobID)
	h.signal()
}

func (h *Handler) acquireRunnerBootstrapAuth(
	ctx, persistCtx context.Context,
	record *state.Record,
	runnerName string,
) (gh.JITConfig, string, bool) {
	if h.disableJITConfig {
		if gen, ok := h.githubClient.(registrationTokenGenerator); ok {
			tok, err := gen.GenerateRepoRegistrationToken(ctx, record.Owner, record.Repository)
			if err != nil {
				h.provisionFailed(ctx, *record, fmt.Errorf("generate registration token: %w", err))
				return gh.JITConfig{}, "", false
			}
			record.RunnerName = runnerName
			return gh.JITConfig{}, tok.Token, true
		}
	}
	jit, err := h.githubClient.GenerateRepoJITConfig(
		ctx, record.Owner, record.Repository, runnerName, h.runnerGroupID, record.Labels,
	)
	if err != nil {
		h.provisionFailed(ctx, *record, fmt.Errorf("generate JIT config: %w", err))
		return gh.JITConfig{}, "", false
	}
	if err := h.store.MarkJITCreated(persistCtx, record.Key, jit.RunnerID, runnerName); err != nil {
		cleanupCtx, cancel := context.WithTimeout(persistCtx, 30*time.Second)
		cleanupErr := h.githubClient.RemoveRepoRunner(cleanupCtx, record.Owner, record.Repository, jit.RunnerID)
		cancel()
		if cleanupErr != nil {
			log.Printf("WARN: remove unpersisted JIT runner %d: %v", jit.RunnerID, cleanupErr)
		}
		h.provisionFailed(ctx, *record, fmt.Errorf("persist JIT runner identity: %w", err))
		return gh.JITConfig{}, "", false
	}
	record.GitHubRunnerID = jit.RunnerID
	record.GitHubRunnerOwned = true
	record.RunnerName = runnerName
	return jit, "", true
}

const (
	// Each try costs about four GitHub requests.
	budgetRetryInterval = 15 * time.Minute
	// GitHub cancels a job that has waited 24 hours for a self-hosted runner.
	maxQueuedJobAge = 24 * time.Hour
)

func (h *Handler) reserveBudget(ctx context.Context, record state.Record, resolvedSize string, spotPref *bool) bool {
	if h.budgetTracker == nil || !h.budgetTracker.Enabled() {
		return true
	}
	useSpot := compute.ResolveSpot(h.defaultSpot, spotPref)
	providerName := h.provider
	size := compute.PricingSize(h.computeClient, resolvedSize, h.defaultInstanceSize)
	hourlyUSD := router.HourlyRateForMode(providerName, size, useSpot, h.hourlyRateOverrides)
	if est, ok := h.computeClient.(spotRateEstimator); ok {
		providerName, size, hourlyUSD = est.EstimateHourlyRateForMode(resolvedSize, spotPref)
	} else if est, ok := h.computeClient.(rateEstimator); ok {
		providerName, size, hourlyUSD = est.EstimateHourlyRate(resolvedSize)
	}
	err := h.budgetTracker.Reserve(budget.Reservation{
		Key:           record.Key,
		Repository:    record.Owner + "/" + record.Repository,
		Provider:      providerName,
		Size:          size,
		Spot:          useSpot,
		HourlyRateUSD: hourlyUSD,
	})
	if err == nil {
		return true
	}
	h.provisionFailed(ctx, record, err)
	return false
}

// deferForBudget keeps a job waiting without using up its attempts. The cap can
// clear when a runner finishes or when the day or month ends.
func (h *Handler) deferForBudget(ctx context.Context, record state.Record, cause error) {
	if err := h.removeIdleJIT(ctx, record); err != nil {
		log.Printf("WARN: remove JIT runner after budget block for %s: %v", record.Key, err)
	}
	policy := state.DeferPolicy{MaxAge: maxQueuedJobAge}
	if err := h.store.DeferProvisioningDemand(context.WithoutCancel(ctx), record.Key, cause.Error(), time.Now().Add(budgetRetryInterval), policy); err != nil {
		log.Printf("ERROR: defer provision for %s after budget block: %v", record.Key, err)
	}
}

func (h *Handler) requireQueuedJob(ctx context.Context, record state.Record) bool {
	current, found, err := h.store.Get(ctx, record.Key)
	if err == nil && !found {
		err = fmt.Errorf("job demand record is unavailable")
	}
	if err != nil || !found {
		h.deferDemandCheck(ctx, record, fmt.Errorf("read current job demand: %w", err))
		return false
	}
	if current.JobCompleted {
		if err := h.removeIdleJIT(ctx, record); err != nil {
			h.deferDemandCheck(ctx, record, err)
			return false
		}
		if err := h.retireProvisioning(context.WithoutCancel(ctx), record.Key); err != nil {
			h.provisionFailed(ctx, record, err)
		}
		return false
	}
	status, err := h.githubClient.WorkflowJobStatus(ctx, record.Owner, record.Repository, record.JobID)
	if err != nil {
		h.deferDemandCheck(ctx, record, fmt.Errorf("verify current workflow job demand: %w", err))
		return false
	}
	if status == gh.JobQueued {
		return true
	}
	if err := h.removeIdleJIT(ctx, record); err != nil {
		h.deferDemandCheck(ctx, record, err)
		return false
	}
	if err := h.retireProvisioning(context.WithoutCancel(ctx), record.Key); err != nil {
		h.provisionFailed(ctx, record, fmt.Errorf("retire job without queued demand: %w", err))
		return false
	}
	log.Printf("Retired stale runner demand for %s: job is %s", record.Key, status)
	h.signal()
	return false
}

func (h *Handler) removeIdleJIT(ctx context.Context, record state.Record) error {
	if record.GitHubRunnerID == 0 || !record.GitHubRunnerOwned {
		return nil
	}
	// GitHub atomically rejects deregistration while another job is running.
	if err := h.githubClient.RemoveRepoRunner(ctx, record.Owner, record.Repository, record.GitHubRunnerID); err != nil {
		return fmt.Errorf("deregister runner without original job demand: %w", err)
	}
	if err := h.store.ClearJIT(context.WithoutCancel(ctx), record.Key, record.Guard()); err != nil {
		return fmt.Errorf("clear retired runner registration: %w", err)
	}
	return nil
}

func (h *Handler) demandDeferSpec(record state.Record, cause error) (time.Time, state.DeferPolicy) {
	retryAt, rateLimited := gh.RateLimitReset(cause)
	countFailure := !rateLimited && gh.PersistentClientError(cause)
	switch {
	case rateLimited:
		retryAt = clampThrottleRetryAt(retryAt)
	case countFailure:
		retryAt = time.Now().Add(retryDelay(record.ReconcileFailures + 1))
	default:
		retryAt = time.Now().Add(time.Minute)
	}
	return retryAt, state.DeferPolicy{
		MaxAttempts:   h.maxAttempts,
		CountFailure:  countFailure,
		CountThrottle: rateLimited,
		MaxAge:        h.maxRunnerAge,
	}
}

func (h *Handler) deferDemandCheck(ctx context.Context, record state.Record, cause error) {
	if ctx.Err() != nil {
		h.provisionFailed(ctx, record, cause)
		return
	}
	retryAt, policy := h.demandDeferSpec(record, cause)
	// The job may already have waited long for a spend cap.
	policy.MaxAge = max(policy.MaxAge, maxQueuedJobAge)
	if err := h.store.DeferProvisioningDemand(context.WithoutCancel(ctx), record.Key, cause.Error(), retryAt, policy); err != nil {
		log.Printf("ERROR: defer job demand check for %s: %v", record.Key, err)
	}
	log.Printf("WARN: retained runner demand for %s pending GitHub confirmation: %v", record.Key, cause)
	h.signal()
}

func (h *Handler) retireProvisioning(ctx context.Context, key string) error {
	record, found, err := h.store.Get(ctx, key)
	if err != nil {
		return fmt.Errorf("read obsolete provision: %w", err)
	}
	if !found {
		return fmt.Errorf("obsolete provision record not found")
	}
	if record.InstanceID == "" {
		// Both gates run before CreateRunner, and the JIT registration has
		// already been safely removed. No provider identity needs cleanup.
		return h.store.MarkDeleted(ctx, key)
	}
	// Completion must become authoritative before releasing this worker's claim.
	if err := h.store.MarkCompleted(ctx, key); err != nil {
		return fmt.Errorf("mark obsolete provision completed: %w", err)
	}
	if err := h.store.ReleaseClaim(ctx, key, state.WorkProvision); err != nil {
		return fmt.Errorf("release obsolete provision claim: %w", err)
	}
	return h.store.ScheduleDeletion(ctx, key, record.Guard())
}

func (h *Handler) provisionFailed(ctx context.Context, record state.Record, err error) {
	persistCtx := context.WithoutCancel(ctx)
	if ctx.Err() != nil {
		if releaseErr := h.store.ReleaseClaim(persistCtx, record.Key, state.WorkProvision); releaseErr != nil {
			log.Printf("ERROR: release canceled provision claim for %s: %v", record.Key, releaseErr)
		}
		return
	}
	if retryAt, rateLimited := gh.RateLimitReset(err); rateLimited {
		if stateErr := h.store.DeferRateLimitedWork(
			persistCtx, record.Key, state.WorkProvision, err.Error(), clampThrottleRetryAt(retryAt), h.maxAttempts,
		); stateErr != nil {
			log.Printf("ERROR: defer rate-limited provision for %s: %v", record.Key, stateErr)
		}
		return
	}
	if errors.Is(err, budget.ErrBudgetExceeded) && !errors.Is(err, compute.ErrCreateOutcomeUnknown) {
		h.deferForBudget(ctx, record, err)
		return
	}
	if errors.Is(err, compute.ErrCreateOutcomeUnknown) {
		if stateErr := h.markOrphaned(persistCtx, record, err, state.WorkProvision); stateErr != nil {
			log.Printf("ERROR: persist ambiguous provider create for %s: %v", record.Key, stateErr)
		}
		log.Printf("ERROR: provider create outcome for %s is unknown; automatic retry disabled", record.Key)
		return
	}
	if record.Attempts >= h.maxAttempts {
		cleanupCtx, cancel := context.WithTimeout(persistCtx, 30*time.Second)
		cleanupErr := h.computeClient.CleanupRunner(cleanupCtx, record.Key)
		cancel()
		if errors.Is(cleanupErr, compute.ErrOwnershipMismatch) {
			if stateErr := h.markOrphaned(persistCtx, record, cleanupErr, state.WorkProvision); stateErr != nil {
				log.Printf("ERROR: persist orphaned failed provision for %s: %v", record.Key, stateErr)
			}
			log.Printf("ERROR: failed provision for %s requires operator cleanup: %v", record.Key, cleanupErr)
			return
		}
		if cleanupErr != nil {
			log.Printf("WARN: clean up exhausted provision for %s: %v", record.Key, cleanupErr)
		}
		if record.GitHubRunnerID != 0 && record.GitHubRunnerOwned {
			removeCtx, removeCancel := context.WithTimeout(persistCtx, 30*time.Second)
			removeErr := h.githubClient.RemoveRepoRunner(removeCtx, record.Owner, record.Repository, record.GitHubRunnerID)
			removeCancel()
			if removeErr != nil {
				log.Printf("WARN: deregister exhausted JIT runner %d: %v", record.GitHubRunnerID, removeErr)
			} else if clearErr := h.store.ClearJIT(persistCtx, record.Key, record.Guard()); clearErr != nil {
				log.Printf("WARN: clear exhausted JIT runner %d: %v", record.GitHubRunnerID, clearErr)
			}
		}
	}
	retryAt := time.Now().Add(retryDelay(record.Attempts))
	if stateErr := h.store.MarkProvisionFailed(persistCtx, record.Key, err.Error(), retryAt, h.maxAttempts); stateErr != nil {
		log.Printf("ERROR: persist provisioning failure for %s: %v", record.Key, stateErr)
	}
	log.Printf("ERROR: provision attempt %d for %s: %v", record.Attempts, record.Key, err)
	h.signal()
}

func (h *Handler) delete(ctx context.Context, record state.Record) {
	persistCtx := context.WithoutCancel(ctx)
	checker, confirmsAbsence := h.computeClient.(instanceAbsenceChecker)
	var deleteErr error
	if !confirmsAbsence || record.DeletionAcceptedID != record.InstanceID {
		deleteErr = h.computeClient.DeleteRunner(ctx, record.InstanceID, record.Key)
		if deleteErr == nil && confirmsAbsence {
			deleteErr = h.store.MarkDeletionAccepted(persistCtx, record.Key, record.InstanceID)
		}
	}
	if err := deleteErr; err != nil {
		if h.releaseCanceledDelete(ctx, persistCtx, record) {
			return
		}
		if errors.Is(err, compute.ErrOwnershipMismatch) {
			if stateErr := h.markOrphaned(persistCtx, record, err, state.WorkDelete); stateErr != nil {
				log.Printf("ERROR: persist orphaned runner %s: %v", record.Key, stateErr)
			}
			log.Printf("ERROR: runner %s requires operator cleanup: %v", record.Key, err)
			return
		}
		retryAt := time.Now().Add(retryDelay(record.DeleteAttempts))
		if stateErr := h.store.MarkDeleteFailed(persistCtx, record.Key, err.Error(), retryAt, h.maxAttempts); stateErr != nil {
			log.Printf("ERROR: persist deletion failure for %s: %v", record.Key, stateErr)
		}
		log.Printf("ERROR: delete attempt %d for %s: %v", record.DeleteAttempts, record.Key, err)
		h.signal()
		return
	}
	if confirmsAbsence {
		// A successful DELETE is asynchronous. Until GET returns 404, tag
		// indexes may still list this ID while GET exposes no ownership tags.
		// Never re-delete it or run duplicate cleanup during that transition.
		absent, err := checker.RunnerAbsent(ctx, record.InstanceID)
		if err != nil || !absent {
			if h.releaseCanceledDelete(ctx, persistCtx, record) {
				return
			}
			message := "provider deletion accepted; awaiting confirmed absence"
			if err != nil {
				message = fmt.Sprintf("confirm accepted provider deletion: %v", err)
				log.Printf("WARN: %s for %s", message, record.Key)
			}
			confirmPolicy := state.DeferPolicy{
				MaxAttempts: max(h.maxAttempts*4, 10),
				MaxAge:      h.maxRunnerAge,
			}
			retryAt := time.Now().Add(retryDelay(record.ConfirmAttempts + 1))
			if stateErr := h.store.DeferDeletionConfirmation(persistCtx, record.Key, message, retryAt, confirmPolicy); stateErr != nil {
				log.Printf("ERROR: defer deletion confirmation for %s: %v", record.Key, stateErr)
				if releaseErr := h.store.ReleaseClaim(persistCtx, record.Key, state.WorkDelete); releaseErr != nil {
					log.Printf("ERROR: release deletion confirmation claim for %s: %v", record.Key, releaseErr)
				}
			}
			return
		}
	}
	var cleanupErr error
	if cleaner, ok := h.computeClient.(interface {
		CleanupRunnerExcept(context.Context, string, string) error
	}); ok && confirmsAbsence {
		cleanupErr = cleaner.CleanupRunnerExcept(ctx, record.Key, record.InstanceID)
	} else {
		cleanupErr = h.computeClient.CleanupRunner(ctx, record.Key)
	}
	if err := cleanupErr; err != nil {
		if h.releaseCanceledDelete(ctx, persistCtx, record) {
			return
		}
		retryAt := time.Now().Add(retryDelay(record.DeleteAttempts))
		if stateErr := h.store.MarkDeleteFailed(persistCtx, record.Key, err.Error(), retryAt, h.maxAttempts); stateErr != nil {
			log.Printf("ERROR: persist duplicate cleanup failure for %s: %v", record.Key, stateErr)
		}
		h.signal()
		return
	}
	if record.GitHubRunnerID != 0 && record.GitHubRunnerOwned {
		if err := h.githubClient.RemoveRepoRunner(ctx, record.Owner, record.Repository, record.GitHubRunnerID); err != nil {
			if h.releaseCanceledDelete(ctx, persistCtx, record) {
				return
			}
			if resetAt, rateLimited := gh.RateLimitReset(err); rateLimited {
				if stateErr := h.store.DeferRateLimitedWork(
					persistCtx, record.Key, state.WorkDelete, err.Error(), clampThrottleRetryAt(resetAt), h.maxAttempts,
				); stateErr != nil {
					log.Printf("ERROR: defer rate-limited deletion for %s: %v", record.Key, stateErr)
				}
				h.signal()
				return
			}
			retryAt := time.Now().Add(retryDelay(record.DeleteAttempts))
			if stateErr := h.store.MarkDeleteFailed(persistCtx, record.Key, err.Error(), retryAt, h.maxAttempts); stateErr != nil {
				log.Printf("ERROR: persist GitHub runner deletion failure for %s: %v", record.Key, stateErr)
			}
			h.signal()
			return
		}
	}
	h.finishRunnerCleanup(ctx, record)
}

func (h *Handler) finishRunnerCleanup(ctx context.Context, record state.Record) {
	persistCtx := context.WithoutCancel(ctx)
	// Finish settlement while the durable delete claim can still be retried.
	// After the state transition the same job may reserve a replacement.
	if err := h.budgetTracker.Settle(record.Key); err != nil {
		message := fmt.Sprintf("settle deleted runner budget: %v", err)
		log.Printf("WARN: %s for %s", message, record.Key)
		if _, deferErr := h.store.DeferReassignmentDemand(persistCtx, record.Key, message, time.Now().Add(retryDelay(record.DeleteAttempts)), state.DeferPolicy{}); deferErr != nil {
			log.Printf("ERROR: persist budget settlement retry for %s: %v", record.Key, deferErr)
			if releaseErr := h.store.ReleaseClaim(persistCtx, record.Key, state.WorkDelete); releaseErr != nil {
				log.Printf("ERROR: release budget settlement claim for %s: %v", record.Key, releaseErr)
			}
		}
		return
	}
	queued, err := h.recheckCleanedRunnerDemand(ctx, record)
	if err != nil {
		if h.releaseCanceledDelete(ctx, persistCtx, record) {
			return
		}
		retryAt, policy := h.demandDeferSpec(record, err)
		terminated, stateErr := h.store.DeferReassignmentDemand(persistCtx, record.Key, err.Error(), retryAt, policy)
		if stateErr != nil {
			log.Printf("ERROR: defer reassigned runner demand for %s: %v", record.Key, stateErr)
		} else if terminated {
			log.Printf("WARN: exhausted reassigned demand verification for %s; marked deleted without replenishment: %v", record.Key, err)
		}
		return
	}
	restored, err := h.store.FinishDeletedRunner(persistCtx, record.Key, queued)
	if err != nil {
		log.Printf("ERROR: persist deleted runner %s: %v", record.Key, err)
		retryAt := time.Now().Add(retryDelay(record.DeleteAttempts))
		if stateErr := h.store.MarkDeleteFailed(persistCtx, record.Key, err.Error(), retryAt, h.maxAttempts); stateErr != nil {
			log.Printf("ERROR: release failed deletion state for %s: %v", record.Key, stateErr)
			if releaseErr := h.store.ReleaseClaim(persistCtx, record.Key, state.WorkDelete); releaseErr != nil {
				log.Printf("ERROR: release stuck deletion claim for %s: %v", record.Key, releaseErr)
			}
		}
		h.signal()
		return
	}
	log.Printf("Deleted owned runner instance %s for %s", record.InstanceID, record.Key)
	if restored {
		log.Printf("Restored queued original job demand for %s after reassigned runner completion", record.Key)
		h.signal()
	}
}

func (h *Handler) recheckCleanedRunnerDemand(ctx context.Context, record state.Record) (bool, error) {
	if !record.RecheckDemand || record.JobCompleted {
		return false, nil
	}
	current, found, err := h.store.Get(ctx, record.Key)
	if err != nil {
		return false, fmt.Errorf("read reassigned demand: %w", err)
	}
	if !found {
		return false, fmt.Errorf("reassigned demand record is unavailable")
	}
	if current.JobCompleted {
		return false, nil
	}
	repoKey := strings.ToLower(record.Owner + "/" + record.Repository)
	if _, isPublicRepo := h.allowedPublicRepositories[repoKey]; isPublicRepo {
		if current.ReassignedRunID <= 0 {
			log.Printf("SECURITY: owned runner %d (%s) completed reassigned job without run ID on public repository %s; halting replacement provisioning", record.GitHubRunnerID, record.Key, repoKey)
			return false, nil
		}
		trusted, trustErr := h.githubClient.TrustedWorkflowRun(ctx, record.Owner, record.Repository, current.ReassignedRunID)
		if trustErr != nil {
			return false, fmt.Errorf("verify reassigned workflow run %d on public repository: %w", current.ReassignedRunID, trustErr)
		}
		if !trusted {
			log.Printf("SECURITY: owned runner %d (%s) executed untrusted workflow run %d on public repository %s; halting replacement provisioning", record.GitHubRunnerID, record.Key, current.ReassignedRunID, repoKey)
			return false, nil
		}
	}
	status, err := h.githubClient.WorkflowJobStatus(ctx, record.Owner, record.Repository, record.JobID)
	if err != nil {
		return false, fmt.Errorf("confirm original job demand after reassignment: %w", err)
	}
	return status == gh.JobQueued, nil
}

func (h *Handler) releaseCanceledDelete(ctx, persistCtx context.Context, record state.Record) bool {
	if !errors.Is(ctx.Err(), context.Canceled) {
		return false
	}
	if releaseErr := h.store.ReleaseClaim(persistCtx, record.Key, state.WorkDelete); releaseErr != nil {
		log.Printf("ERROR: release canceled deletion claim for %s: %v", record.Key, releaseErr)
	}
	return true
}

func (h *Handler) validateRepository(repo RepoInfo) (string, bool, error) {
	if !safeNameRegex.MatchString(repo.Owner.Login) || !safeRepoNameRegex.MatchString(strings.ToLower(repo.Name)) {
		return "", false, fmt.Errorf("invalid owner or repository name")
	}
	fullName := strings.ToLower(repo.Owner.Login + "/" + repo.Name)
	if !strings.EqualFold(repo.FullName, fullName) {
		return "", false, fmt.Errorf("repository identity fields disagree")
	}
	if !repo.Private {
		if _, ok := h.allowedPublicRepositories[fullName]; !ok {
			return fullName, false, nil
		}
	}
	if _, ok := h.allowedRepositories[fullName]; !ok {
		return fullName, false, nil
	}
	return fullName, true, nil
}

func (h *Handler) authorizeLabels(requested []string) ([]string, bool, error) {
	for _, raw := range requested {
		if strings.EqualFold(strings.TrimSpace(raw), h.requiredLabel) {
			labels, err := h.validateLabels(requested)
			return labels, true, err
		}
	}
	return nil, false, nil
}

func (h *Handler) validateLabels(requested []string) ([]string, error) {
	seenRequired := false
	result := make([]string, 0, len(requested))
	seen := make(map[string]struct{}, len(requested))
	for _, raw := range requested {
		key := strings.ToLower(strings.TrimSpace(raw))
		canonical, ok := h.allowedLabels[key]
		if !ok {
			return nil, fmt.Errorf("label %q is not allowlisted", raw)
		}
		if key == h.requiredLabel {
			seenRequired = true
		}
		if _, duplicate := seen[key]; !duplicate {
			result = append(result, canonical)
			seen[key] = struct{}{}
		}
	}
	if !seenRequired {
		return nil, fmt.Errorf("required label %q is missing", h.requiredLabel)
	}
	return result, nil
}

func (h *Handler) signal() {
	select {
	case h.notify <- struct{}{}:
	default:
	}
}

func validRepository(repo string) bool {
	parts := strings.Split(repo, "/")
	return len(parts) == 2 && safeNameRegex.MatchString(parts[0]) && safeRepoNameRegex.MatchString(strings.ToLower(parts[1]))
}

func jobKey(repository string, jobID int64) string {
	return fmt.Sprintf("%s:%d", strings.ToLower(repository), jobID)
}

func runnerName(repository string, jobID int64) string {
	base := strings.Map(func(character rune) rune {
		if character >= 'a' && character <= 'z' || character >= '0' && character <= '9' {
			return character
		}
		return '-'
	}, strings.ToLower(repository))
	hash := sha256.Sum256([]byte(jobKey(repository, jobID)))
	suffix := "-" + hex.EncodeToString(hash[:6])
	maxBase := 63 - len("eph-") - len(suffix)
	if len(base) > maxBase {
		base = base[:maxBase]
	}
	base = strings.TrimRight(base, "-")
	return "eph-" + base + suffix
}

func looksLikeEphemeralRunnerName(name string) bool {
	if !strings.HasPrefix(name, "eph-") || len(name) < len("eph-x-")+12 {
		return false
	}
	suffix := name[len(name)-12:]
	_, err := hex.DecodeString(suffix)
	return err == nil
}

func retryDelay(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	if attempt > 6 {
		attempt = 6
	}
	return time.Duration(1<<(attempt-1)) * 5 * time.Second
}

func clampThrottleRetryAt(retryAt time.Time) time.Time {
	now := time.Now()
	floor := now.Add(5 * time.Second)
	if retryAt.After(floor) {
		return retryAt
	}
	jitter := time.Duration(uint64(now.UnixNano()) % uint64(time.Second))
	return floor.Add(jitter)
}

func writeResponse(w http.ResponseWriter, status int, message string) {
	w.WriteHeader(status)
	_, _ = fmt.Fprint(w, message)
}
