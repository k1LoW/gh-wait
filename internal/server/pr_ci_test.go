package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/google/go-github/v83/github"
	"github.com/k1LoW/gh-wait/internal/action"
	"github.com/k1LoW/gh-wait/internal/checker"
	"github.com/k1LoW/gh-wait/internal/rule"
)

func TestCheckRulesCICompletedWaitsForAllCommitStatuses(t *testing.T) {
	var finished atomic.Bool
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch req.URL.Path {
		case "/repos/owner/repo/pulls/1":
			fmt.Fprint(w, `{"head":{"sha":"testsha"}}`)
		case "/repos/owner/repo/commits/testsha/status":
			state := "pending"
			if finished.Load() {
				state = "success"
			}
			// GitHub reports the combined state as failure if any context fails,
			// even if a different context is still pending.
			fmt.Fprintf(w, `{"state":"failure","statuses":[{"context":"ci/build","state":"failure"},{"context":"ci/test","state":%q}],"total_count":2,"sha":"testsha"}`, state)
		case "/repos/owner/repo/commits/testsha/check-runs":
			fmt.Fprint(w, `{"total_count":0,"check_runs":[]}`)
		default:
			t.Errorf("unexpected request: %s", req.URL.Path)
			http.NotFound(w, req)
		}
	}))
	defer api.Close()
	client := github.NewClient(api.Client())
	base, err := url.Parse(api.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	client.BaseURL = base
	s := NewState(0)
	s.AddRule(&rule.WatchRule{
		ID: "r1", Type: "pr", Repo: "owner/repo", Number: 1,
		Conditions: []string{"ci-completed"}, Actions: []string{"open"}, Status: "watching",
	})
	checks := map[string]checker.Checker{"pr": checker.NewPRChecker(client, "")}
	opener := &mockAction{}
	actions := map[string]action.Action{"open": opener}

	// First poll seeds existing states; subsequent poll should still watch the pending context.
	CheckRules(context.Background(), s, checks, actions)
	CheckRules(context.Background(), s, checks, actions)
	if got := len(opener.executed); got != 0 {
		t.Fatalf("action executed %d times while a context was pending", got)
	}
	if got := len(s.WatchingRules()); got != 1 {
		t.Fatalf("expected one watching rule, got %d", got)
	}

	// Combined state stays failure, but the remaining context now completes.
	finished.Store(true)
	CheckRules(context.Background(), s, checks, actions)
	if got := len(opener.executed); got != 1 {
		t.Errorf("action executed %d times after all contexts completed, want 1", got)
	}
	if got := len(s.WatchingRules()); got != 0 {
		t.Errorf("expected one-shot rule removed after completion, got %d watching", got)
	}
}
