package cmd

import (
	"slices"
	"testing"

	"github.com/spf13/cobra"
)

func TestParseWatchFlagsActions(t *testing.T) {
	tests := []struct {
		name    string
		open    bool
		notify  bool
		want    []string
	}{
		{"no flags", false, false, []string{"log"}},
		{"open only", true, false, []string{"open"}},
		{"notify only", false, true, []string{"notify"}},
		{"open and notify", true, true, []string{"open", "notify"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := &cobra.Command{}
			registerWatchFlags(cmd, "pr")
			if tt.open {
				_ = cmd.Flags().Set("open", "true")
			}
			if tt.notify {
				_ = cmd.Flags().Set("notify", "true")
			}

			_, _, _, _, _, actions, err := parseWatchFlags(cmd, nil)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !slices.Equal(actions, tt.want) {
				t.Errorf("actions = %v, want %v", actions, tt.want)
			}
		})
	}
}

func TestResolveRepoWithHost(t *testing.T) {
	tests := []struct {
		repo     string
		wantHost string
		wantRepo string
	}{
		{"ghe.example.com/org/project", "ghe.example.com", "org/project"},
		{"GHE.example.com/org/project", "ghe.example.com", "org/project"},
		{"github.com/owner/repo", "github.com", "owner/repo"},
	}
	for _, tt := range tests {
		t.Run(tt.repo, func(t *testing.T) {
			cmd := &cobra.Command{}
			registerWatchFlags(cmd, "pr")
			_ = cmd.Flags().Set("repo", tt.repo)
			host, repo, err := resolveRepo(cmd)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if host != tt.wantHost || repo != tt.wantRepo {
				t.Errorf("resolveRepo() = (%q, %q), want (%q, %q)", host, repo, tt.wantHost, tt.wantRepo)
			}
		})
	}
}

func TestResolveRepoDefaultHost(t *testing.T) {
	t.Setenv("GH_HOST", "ghe.example.com")
	cmd := &cobra.Command{}
	registerWatchFlags(cmd, "pr")
	_ = cmd.Flags().Set("repo", "org/project")
	host, repo, err := resolveRepo(cmd)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if host != "ghe.example.com" || repo != "org/project" {
		t.Errorf("resolveRepo() = (%q, %q), want GH_HOST to be used", host, repo)
	}
}

func TestBuildWatchURL(t *testing.T) {
	tests := []struct {
		ruleType string
		host     string
		want     string
	}{
		{"pr", "", "https://github.com/owner/repo/pull/1"},
		{"pr", "github.com", "https://github.com/owner/repo/pull/1"},
		{"pr", "ghe.example.com", "https://ghe.example.com/owner/repo/pull/1"},
		{"issue", "ghe.example.com", "https://ghe.example.com/owner/repo/issues/1"},
		{"discussion", "ghe.example.com", "https://ghe.example.com/owner/repo/discussions/1"},
		{"workflow", "ghe.example.com", "https://ghe.example.com/owner/repo/actions/runs/1"},
	}
	for _, tt := range tests {
		cmd := &cobra.Command{}
		registerWatchFlags(cmd, tt.ruleType)
		if got := buildWatchURL(cmd, tt.ruleType, tt.host, "owner/repo", 1); got != tt.want {
			t.Errorf("buildWatchURL(%q, %q) = %q, want %q", tt.ruleType, tt.host, got, tt.want)
		}
	}
}
