package checker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/google/go-github/v83/github"
	"github.com/k1LoW/gh-wait/internal/rule"
)

func TestPRCheckerCICompletedCommitStatuses(t *testing.T) {
	tests := []struct {
		name      string
		combined  string
		pages     [][]string
		checkRuns []string
		want      bool
	}{
		{name: "failure with pending status", combined: "failure", pages: [][]string{{"failure", "pending"}}},
		{name: "error with pending status", combined: "failure", pages: [][]string{{"error", "pending"}}},
		{name: "pending on later page", combined: "failure", pages: [][]string{{"failure"}, {"pending"}}},
		{name: "only failed and successful statuses", combined: "failure", pages: [][]string{{"failure", "success"}}, want: true},
		{name: "all pages complete", combined: "failure", pages: [][]string{{"failure"}, {"success"}}, want: true},
		{name: "only pending status", combined: "pending", pages: [][]string{{"pending"}}},
		{name: "no statuses or check runs", combined: "pending", pages: [][]string{{}}},
		{name: "check runs only", combined: "pending", pages: [][]string{{}}, checkRuns: []string{"completed"}, want: true},
		{name: "pending check run", combined: "success", pages: [][]string{{"success"}}, checkRuns: []string{"in_progress"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch req.URL.Path {
				case "/repos/owner/repo/pulls/1":
					fmt.Fprint(w, `{"head":{"sha":"testsha"}}`)
				case "/repos/owner/repo/commits/testsha/status":
					page := 0
					if req.URL.Query().Get("page") == "2" {
						page = 1
					}
					statuses := make([]map[string]string, 0, len(tt.pages[page]))
					total := 0
					for _, states := range tt.pages {
						total += len(states)
					}
					for i, state := range tt.pages[page] {
						statuses = append(statuses, map[string]string{"state": state, "context": fmt.Sprintf("ci/%d/%d", page, i)})
					}
					if page+1 < len(tt.pages) {
						w.Header().Set("Link", fmt.Sprintf("<http://%s%s?page=2>; rel=\"next\"", req.Host, req.URL.Path))
					}
					if err := json.NewEncoder(w).Encode(map[string]any{"state": tt.combined, "statuses": statuses, "total_count": total, "sha": "testsha"}); err != nil {
						t.Error(err)
					}
				case "/repos/owner/repo/commits/testsha/check-runs":
					runs := make([]map[string]string, 0, len(tt.checkRuns))
					for _, state := range tt.checkRuns {
						runs = append(runs, map[string]string{"status": state})
					}
					if err := json.NewEncoder(w).Encode(map[string]any{"total_count": len(runs), "check_runs": runs}); err != nil {
						t.Error(err)
					}
				default:
					t.Errorf("unexpected request path: %s", req.URL.Path)
					http.NotFound(w, req)
				}
			}))
			defer server.Close()
			client := github.NewClient(server.Client())
			base, err := url.Parse(server.URL + "/")
			if err != nil {
				t.Fatal(err)
			}
			client.BaseURL = base
			checker := NewPRChecker(client, "")
			r := &rule.WatchRule{Repo: "owner/repo", Number: 1, Conditions: []string{"ci-completed"}}
			got, selfFiltered, err := checker.Check(context.Background(), r)
			if err != nil || selfFiltered || got != tt.want {
				t.Errorf("Check() = (%v, %v, %v), want (%v, false, nil)", got, selfFiltered, err, tt.want)
			}
			if !tt.want && r.HasFiredForState("ci-completed", "testsha") {
				t.Error("incomplete CI was recorded as fired")
			}
		})
	}
}
