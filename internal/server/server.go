package server

import (
	"context"
	crand "crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/cli/go-gh/v2/pkg/auth"
	"github.com/k1LoW/donegroup"
	"github.com/k1LoW/gh-wait/internal/action"
	"github.com/k1LoW/gh-wait/internal/checker"
	"github.com/k1LoW/gh-wait/internal/rule"
	"github.com/k1LoW/gh-wait/version"
)

const (
	backupDelay = 1 * time.Second
)

type State struct {
	mu         sync.RWMutex
	rules      []*rule.WatchRule
	shutdownCh chan struct{}
	backupCh   chan struct{}
	port       int

	// Per-rule polling goroutine management
	ruleLoopMu sync.Mutex
	ruleLoops  map[string]context.CancelFunc
	checkers   *checkerPool
	actions    map[string]action.Action
	parentCtx  context.Context
}

func NewState(port int) *State {
	return &State{
		rules:      make([]*rule.WatchRule, 0),
		shutdownCh: make(chan struct{}, 1),
		backupCh:   make(chan struct{}, 1),
		port:       port,
		ruleLoops:  make(map[string]context.CancelFunc),
	}
}

func (s *State) AddRule(r *rule.WatchRule) {
	// Pre-compile ignore-user regexps so clones can share the cache.
	r.CompiledIgnoreUsers()
	s.mu.Lock()
	isNew := true
	// Deduplicate by ID
	for i, existing := range s.rules {
		if existing.ID == r.ID {
			s.rules[i] = r
			isNew = false
			break
		}
	}
	if isNew {
		s.rules = append(s.rules, r)
	}
	s.mu.Unlock()
	s.notifyBackup()
	if isNew && r.Status == "watching" {
		s.startRuleLoop(r.ID)
	}
}

func (s *State) Rules() []*rule.WatchRule {
	s.mu.RLock()
	defer s.mu.RUnlock()
	result := make([]*rule.WatchRule, len(s.rules))
	for i, r := range s.rules {
		result[i] = r.Clone()
	}
	return result
}

func (s *State) RemoveRule(id string) bool {
	s.stopRuleLoop(id)
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, r := range s.rules {
		if r.ID == id {
			s.rules = append(s.rules[:i], s.rules[i+1:]...)
			s.notifyBackup()
			return true
		}
	}
	return false
}

func (s *State) UpdateRule(r *rule.WatchRule) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, existing := range s.rules {
		if existing.ID == r.ID {
			s.rules[i] = r
			s.notifyBackup()
			return
		}
	}
}

// updateLastCheckedAt updates only LastCheckedAt without triggering a backup.
func (s *State) updateLastCheckedAt(id string, t time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, existing := range s.rules {
		if existing.ID == id {
			s.rules[i].LastCheckedAt = t
			return
		}
	}
}

// syncFiredStates deep-copies FiredStates and SeededStates from a cloned
// rule back to the original without triggering a backup.
func (s *State) syncFiredStates(r *rule.WatchRule) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, existing := range s.rules {
		if existing.ID == r.ID {
			if r.FiredStates != nil {
				cp := make(map[string]string, len(r.FiredStates))
				maps.Copy(cp, r.FiredStates)
				s.rules[i].FiredStates = cp
			} else {
				s.rules[i].FiredStates = nil
			}
			if r.SeededStates != nil {
				cp := make(map[string]string, len(r.SeededStates))
				maps.Copy(cp, r.SeededStates)
				s.rules[i].SeededStates = cp
			} else {
				s.rules[i].SeededStates = nil
			}
			return
		}
	}
}

func (s *State) WatchingRules() []*rule.WatchRule {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var result []*rule.WatchRule
	for _, r := range s.rules {
		if r.Status == "watching" {
			result = append(result, r.Clone())
		}
	}
	return result
}

func (s *State) MarkTriggered(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.rules {
		if r.ID == id {
			r.Status = "triggered"
			s.notifyBackup()
			return
		}
	}
}

func (s *State) notifyBackup() {
	select {
	case s.backupCh <- struct{}{}:
	default:
	}
}

// Persistence

func stateDir() (string, error) {
	if v := os.Getenv("XDG_STATE_HOME"); v != "" {
		return filepath.Join(v, "gh-wait"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "state", "gh-wait"), nil
}

func statePath(port int) (string, error) {
	dir, err := stateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, fmt.Sprintf("gh-wait-%d.json", port)), nil
}

func (s *State) Save() error {
	p, err := statePath(s.port)
	if err != nil {
		return err
	}
	dir := filepath.Dir(p)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("failed to create state directory: %w", err)
	}

	rules := s.Rules()
	// Only save watching rules
	var watching []*rule.WatchRule
	for _, r := range rules {
		if r.Status == "watching" {
			watching = append(watching, r)
		}
	}

	b, err := json.Marshal(watching)
	if err != nil {
		return fmt.Errorf("failed to marshal state: %w", err)
	}

	tmp, err := os.CreateTemp(dir, "gh-wait-*.tmp")
	if err != nil {
		return fmt.Errorf("failed to create temp file: %w", err)
	}
	tmpName := tmp.Name()

	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return fmt.Errorf("failed to write state: %w", err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("failed to close temp file: %w", err)
	}

	if err := os.Rename(tmpName, p); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("failed to rename temp file: %w", err)
	}
	return nil
}

func (s *State) Load() error {
	p, err := statePath(s.port)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("failed to read state file: %w", err)
	}
	var rules []*rule.WatchRule
	if err := json.Unmarshal(data, &rules); err != nil {
		return fmt.Errorf("failed to unmarshal state: %w", err)
	}
	for _, r := range rules {
		r.CompiledIgnoreUsers()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rules = rules
	return nil
}

// resolveHosts gives rules saved without a host the host of their URL, so
// their ID and label match the host. Rules that end up with the same ID are
// merged, keeping the later one as AddRule does.
func (s *State) resolveHosts() {
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := false
	index := make(map[string]int, len(s.rules))
	rules := make([]*rule.WatchRule, 0, len(s.rules))
	for _, r := range s.rules {
		if r.ResolveHost() {
			changed = true
		}
		if i, ok := index[r.ID]; ok {
			rules[i] = r
			changed = true
			continue
		}
		index[r.ID] = len(rules)
		rules = append(rules, r)
	}
	s.rules = rules
	if changed {
		s.notifyBackup()
	}
}

func (s *State) backupLoop(ctx context.Context) {
	var timer *time.Timer
	for {
		select {
		case <-s.backupCh:
			if timer != nil {
				timer.Stop()
			}
			timer = time.NewTimer(backupDelay)
		case <-func() <-chan time.Time {
			if timer != nil {
				return timer.C
			}
			return make(chan time.Time)
		}():
			if err := s.Save(); err != nil {
				slog.Error("failed to save state", "error", err)
			}
			timer = nil
		case <-ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			if err := s.Save(); err != nil {
				slog.Error("failed to save state on shutdown", "error", err)
			}
			return
		}
	}
}

// HTTP Handlers

func NewHandler(state *State) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_/api/status", handleStatus(state))
	mux.HandleFunc("POST /_/api/rules", handleAddRule(state))
	mux.HandleFunc("GET /_/api/rules", handleListRules(state))
	mux.HandleFunc("DELETE /_/api/rules/{id}", handleDeleteRule(state))
	mux.HandleFunc("POST /_/api/shutdown", handleShutdown(state))

	// The API decodes JSON without checking Content-Type, so a cross-site
	// "simple" POST (text/plain, no preflight) would otherwise reach
	// state-changing endpoints.
	return http.NewCrossOriginProtection().Handler(mux)
}

// WithLoopbackHostOnly rejects any request whose Host header does not name the
// loopback interface.
//
// Binding to 127.0.0.1 alone does not keep web pages out: through DNS
// rebinding, a page re-resolves its own domain to 127.0.0.1 and fetches its
// own origin, so the browser treats the server as same-origin and the
// response is readable. The browser always sends the name it believes it is
// talking to, so a rebound request carries the attacker's domain in Host.
func WithLoopbackHostOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isLoopbackHost(r.Host) {
			slog.Warn("rejected request with non-loopback Host header", "host", r.Host, "path", r.URL.Path)
			http.Error(w, "forbidden: Host header does not name the loopback interface", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isLoopbackHost(host string) bool {
	if host == "" {
		return false
	}
	h := host
	if hostOnly, _, err := net.SplitHostPort(h); err == nil {
		h = hostOnly
	}
	// "[::1]" without a port fails SplitHostPort.
	h = strings.TrimSuffix(strings.TrimPrefix(h, "["), "]")
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func handleStatus(state *State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rules := state.Rules()
		watchingCount := 0
		for _, r := range rules {
			if r.Status == "watching" {
				watchingCount++
			}
		}
		resp := struct {
			Version       string `json:"version"`
			PID           int    `json:"pid"`
			RuleCount     int    `json:"rule_count"`
			WatchingCount int    `json:"watching_count"`
		}{
			Version:       version.Version,
			PID:           os.Getpid(),
			RuleCount:     len(rules),
			WatchingCount: watchingCount,
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}
}

func handleAddRule(state *State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var wr rule.WatchRule
		if err := json.NewDecoder(r.Body).Decode(&wr); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		wr.ResolveHost()
		state.AddRule(&wr)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(&wr)
	}
}

func handleListRules(state *State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rules := state.Rules()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(rules)
	}
}

func handleDeleteRule(state *State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if state.RemoveRule(id) {
			w.WriteHeader(http.StatusNoContent)
		} else {
			http.Error(w, "rule not found", http.StatusNotFound)
		}
	}
}

func handleShutdown(state *State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		select {
		case state.shutdownCh <- struct{}{}:
		default:
		}
	}
}

// Server lifecycle

func Run(ctx context.Context, addr string, port int) error {
	// Set up file-based logging so background server logs are visible.
	if dir, err := stateDir(); err == nil {
		if err := os.MkdirAll(dir, 0o755); err == nil {
			logPath := filepath.Join(dir, fmt.Sprintf("gh-wait-%d.log", port))
			if f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
				slog.SetDefault(slog.New(slog.NewTextHandler(f, nil)))
				slog.Info("log file opened", "path", logPath)
			}
		}
	}

	state := NewState(port)

	if err := state.Load(); err != nil {
		slog.Warn("failed to load state", "error", err)
	}

	// Created before the checker pool so that shutdown also cancels the
	// pool's shared host initialization.
	ctx, cancel := donegroup.WithCancel(ctx)
	defer cancel()

	// GitHub clients and checkers are created per host on first use. The
	// default host is GH_HOST or gh's only authenticated host, falling back
	// to github.com.
	defaultHost, _ := auth.DefaultHost()
	state.resolveHosts()
	checkers := newCheckerPool(ctx, defaultHost, newGitHubCheckerSet)
	if _, err := checkers.set(checkers.defaultHost); err != nil {
		slog.Warn("failed to initialize GitHub client for default host", "host", checkers.defaultHost, "error", err)
	}
	actions := map[string]action.Action{
		"log":    &action.LogAction{},
		"open":   &action.OpenBrowserAction{},
		"notify": &action.NotifyAction{},
	}

	handler := WithLoopbackHostOnly(NewHandler(state))
	srv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	// Backup loop
	donegroup.Go(ctx, func() error {
		state.backupLoop(ctx)
		return nil
	})

	// Initialize per-rule polling
	state.checkers = checkers
	state.actions = actions
	state.parentCtx = ctx
	state.StartAllRuleLoops()

	// Shutdown listener
	donegroup.Go(ctx, func() error {
		select {
		case <-state.shutdownCh:
			cancel()
		case <-ctx.Done():
		}
		return nil
	})

	// Graceful shutdown via cleanup
	if err := donegroup.Cleanup(ctx, func() error {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutdownCancel()
		return srv.Shutdown(shutdownCtx)
	}); err != nil {
		return fmt.Errorf("failed to register cleanup: %w", err)
	}

	slog.Info("server starting", "addr", addr, "pid", os.Getpid())
	if err := srv.ListenAndServe(); err != http.ErrServerClosed {
		return fmt.Errorf("server error: %w", err)
	}

	if err := donegroup.WaitWithTimeout(ctx, 5*time.Second); err != nil {
		slog.Error("shutdown error", "error", err)
	}
	slog.Info("server stopped")
	return nil
}

// StartAllRuleLoops starts a polling goroutine for each existing watching rule.
func (s *State) StartAllRuleLoops() {
	s.mu.RLock()
	defer s.mu.RUnlock()
	s.ruleLoopMu.Lock()
	defer s.ruleLoopMu.Unlock()
	for _, r := range s.rules {
		if r.Status == "watching" {
			s.startRuleLoopLocked(r.ID)
		}
	}
}

func (s *State) startRuleLoop(id string) {
	s.ruleLoopMu.Lock()
	defer s.ruleLoopMu.Unlock()
	s.startRuleLoopLocked(id)
}

func (s *State) startRuleLoopLocked(id string) {
	if s.parentCtx == nil {
		return
	}
	if _, ok := s.ruleLoops[id]; ok {
		return
	}
	ctx, cancel := context.WithCancel(s.parentCtx) //nolint:gosec // cancel is stored in s.ruleLoops and called by stopRuleLoop
	s.ruleLoops[id] = cancel
	go s.ruleLoop(ctx, id)
}

func (s *State) stopRuleLoop(id string) {
	s.ruleLoopMu.Lock()
	defer s.ruleLoopMu.Unlock()
	if cancel, ok := s.ruleLoops[id]; ok {
		cancel()
		delete(s.ruleLoops, id)
	}
}

func (s *State) ruleLoop(ctx context.Context, id string) {
	// Get the rule's interval for its own ticker
	s.mu.RLock()
	var interval time.Duration
	for _, r := range s.rules {
		if r.ID == id {
			interval = r.PollInterval()
			break
		}
	}
	s.mu.RUnlock()
	if interval == 0 {
		interval = rule.DefaultInterval
	}

	// Jitter the initial tick to avoid thundering herd on the GitHub API
	// when many rules share the same interval.
	n, _ := crand.Int(crand.Reader, big.NewInt(int64(interval)))
	jitter := time.Duration(n.Int64())
	select {
	case <-time.After(jitter):
	case <-ctx.Done():
		return
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			if !pollRule(ctx, interval, func() time.Duration { return s.checkSingleRule(ctx, id) }) {
				return
			}
		case <-ctx.Done():
			return
		}
	}
}

// pollRule runs check for one tick. A tick refused by the checker backoff
// would otherwise lose a whole interval even if credentials were fixed
// meanwhile, so it waits out the remaining backoff and checks once more. It
// retries only once: following each new backoff window that other rules on
// the host open would add checks between regular polls. It returns false when
// ctx ends during the wait.
func pollRule(ctx context.Context, interval time.Duration, check func() time.Duration) bool {
	wait := check()
	if wait <= 0 || wait >= interval {
		return true
	}
	select {
	case <-time.After(wait):
	case <-ctx.Done():
		return false
	}
	check()
	return true
}

// checkSingleRule checks one rule. It returns how long to wait before trying
// again when the check was refused by the checker backoff, and 0 otherwise.
func (s *State) checkSingleRule(ctx context.Context, id string) time.Duration {
	// Get a clone of the rule
	s.mu.RLock()
	var r *rule.WatchRule
	for _, existing := range s.rules {
		if existing.ID == id && existing.Status == "watching" {
			r = existing.Clone()
			break
		}
	}
	s.mu.RUnlock()
	if r == nil {
		return 0
	}

	if s.checkers == nil {
		return 0
	}
	c, err := s.checkers.checkerFor(r)
	if err != nil {
		slog.Error("failed to get checker", "rule_id", r.ID, "host", s.checkers.hostFor(r), "error", err)
		if bo, ok := errors.AsType[*errCheckerBackoff](err); ok {
			return bo.wait
		}
		return 0
	}

	now := time.Now()
	isFirstCheck := r.LastCheckedAt.IsZero()
	s.updateLastCheckedAt(r.ID, now)

	checkRule(ctx, s, c, s.actions, r, now, isFirstCheck)
	return 0
}

// CheckRules checks all watching rules once (used by tests).
func CheckRules(ctx context.Context, state *State, checkers map[string]checker.Checker, act map[string]action.Action) {
	rules := state.WatchingRules()
	now := time.Now()
	for _, r := range rules {
		c, ok := checkers[r.Type]
		if !ok {
			continue
		}
		isFirstCheck := r.LastCheckedAt.IsZero()
		state.updateLastCheckedAt(r.ID, now)
		checkRule(ctx, state, c, act, r, now, isFirstCheck)
	}
}

func checkRule(ctx context.Context, state *State, c checker.Checker, act map[string]action.Action, r *rule.WatchRule, now time.Time, isFirstCheck bool) {
	// On the first check, enable seeding mode so that
	// checkWithTransition records state-based conditions without
	// triggering actions, while event-based conditions (e.g.,
	// commented) still fire normally.
	if isFirstCheck {
		r.Seeding = true
	}

	// Step 1: Check until (termination) conditions.
	// Use CheckState (no transition tracking) because until conditions
	// should match whenever the state holds, not only on transitions.
	if len(r.Until) > 0 {
		untilMatched, untilSelfFiltered, err := c.CheckState(ctx, r, r.Until)
		if err != nil {
			slog.Error("until check failed", "rule_id", r.ID, "error", err)
			state.updateLastCheckedAt(r.ID, r.LastCheckedAt)
			r.Seeding = false
			return
		}
		if untilMatched {
			if !isFirstCheck {
				slog.Info("until condition matched", "rule_id", r.ID, "type", r.Type, "repo", r.Repo, "number", r.Number)
				if !untilSelfFiltered && (len(r.Conditions) == 0 || conditionsOverlapUntil(r.Conditions, r.Until)) {
					executeAction(act, r)
				}
				state.MarkTriggered(r.ID)
				state.RemoveRule(r.ID)
				return
			}
			slog.Info("first check: seeding until state", "rule_id", r.ID, "type", r.Type, "repo", r.Repo, "number", r.Number)
		}
	}

	// Step 2: Check trigger conditions
	if len(r.Conditions) == 0 {
		r.Seeding = false
		return
	}

	matched, selfFiltered, err := c.Check(ctx, r)
	r.Seeding = false
	// Sync FiredStates back (deep copy) after checker may have mutated them.
	state.syncFiredStates(r)
	if err != nil {
		slog.Error("check failed", "rule_id", r.ID, "error", err)
		state.updateLastCheckedAt(r.ID, r.LastCheckedAt)
		return
	}
	if matched {
		slog.Info("condition matched", "rule_id", r.ID, "type", r.Type, "repo", r.Repo, "number", r.Number, "self_filtered", selfFiltered)
		if !selfFiltered {
			executeAction(act, r)
		}

		r.TriggerCount++
		r.LastTriggeredAt = now
		r.LastCheckedAt = now
		state.UpdateRule(r)

		// Step 3: Determine if rule should be removed
		if r.IsOneShot() || (r.MaxCount > 0 && r.TriggerCount >= r.MaxCount) {
			state.MarkTriggered(r.ID)
			state.RemoveRule(r.ID)
		}
	}
}

func conditionsOverlapUntil(conditions, until []string) bool {
	for _, c := range conditions {
		if slices.Contains(until, c) {
			return true
		}
	}
	return false
}

func executeAction(actions map[string]action.Action, r *rule.WatchRule) {
	if len(r.Actions) == 0 {
		slog.Warn("rule has no actions configured", "rule_id", r.ID)
		return
	}
	for _, name := range r.Actions {
		a, ok := actions[name]
		if !ok {
			slog.Warn("unknown action", "rule_id", r.ID, "action", name)
			continue
		}
		slog.Info("executing action", "rule_id", r.ID, "action", name)
		if err := a.Execute(r); err != nil {
			slog.Error("action failed", "rule_id", r.ID, "action", name, "error", err)
		} else {
			slog.Info("action succeeded", "rule_id", r.ID, "action", name)
		}
	}
}
