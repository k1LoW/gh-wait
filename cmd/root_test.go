package cmd

import (
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestParseGitHubURL(t *testing.T) {
	tests := []struct {
		name          string
		raw           string
		wantSub       string
		wantRepo      string
		wantNumber    int
		wantNormURL   string
		wantOK        bool
	}{
		{"PR URL", "https://github.com/owner/repo/pull/42", "pr", "owner/repo", 42, "https://github.com/owner/repo/pull/42", true},
		{"Issue URL", "https://github.com/owner/repo/issues/5", "issue", "owner/repo", 5, "https://github.com/owner/repo/issues/5", true},
		{"PR URL with trailing slash", "https://github.com/owner/repo/pull/42/", "pr", "owner/repo", 42, "https://github.com/owner/repo/pull/42", true},
		{"PR URL with extra path", "https://github.com/owner/repo/pull/42/files", "pr", "owner/repo", 42, "https://github.com/owner/repo/pull/42", true},
		{"GHE URL", "https://ghe.example.com/org/project/pull/100", "pr", "org/project", 100, "https://ghe.example.com/org/project/pull/100", true},
		{"Not a URL", "42", "", "", 0, "", false},
		{"Not a GitHub URL", "https://example.com/foo/bar", "", "", 0, "", false},
		{"Bad number", "https://github.com/owner/repo/pull/abc", "", "", 0, "", false},
		{"Workflow run URL", "https://github.com/owner/repo/actions/runs/23424874935", "workflow", "owner/repo", 23424874935, "https://github.com/owner/repo/actions/runs/23424874935", true},
		{"Workflow run URL with trailing slash", "https://github.com/owner/repo/actions/runs/12345/", "workflow", "owner/repo", 12345, "https://github.com/owner/repo/actions/runs/12345", true},
		{"GHE workflow run URL", "https://ghe.example.com/org/project/actions/runs/99999", "workflow", "org/project", 99999, "https://ghe.example.com/org/project/actions/runs/99999", true},
		{"Discussion URL", "https://github.com/owner/repo/discussions/7", "discussion", "owner/repo", 7, "https://github.com/owner/repo/discussions/7", true},
		{"Discussion URL with trailing slash", "https://github.com/owner/repo/discussions/7/", "discussion", "owner/repo", 7, "https://github.com/owner/repo/discussions/7", true},
		{"GHE discussion URL", "https://ghe.example.com/org/project/discussions/3", "discussion", "org/project", 3, "https://ghe.example.com/org/project/discussions/3", true},
		{"Unknown kind", "https://github.com/owner/repo/actions/123", "", "", 0, "", false},
		{"Zero number", "https://github.com/owner/repo/pull/0", "", "", 0, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sub, repo, num, normURL, ok := parseGitHubURL(tt.raw)
			if ok != tt.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tt.wantOK)
			}
			if !ok {
				return
			}
			if sub != tt.wantSub {
				t.Errorf("subcommand = %q, want %q", sub, tt.wantSub)
			}
			if repo != tt.wantRepo {
				t.Errorf("repo = %q, want %q", repo, tt.wantRepo)
			}
			if num != tt.wantNumber {
				t.Errorf("number = %d, want %d", num, tt.wantNumber)
			}
			if normURL != tt.wantNormURL {
				t.Errorf("normalizedURL = %q, want %q", normURL, tt.wantNormURL)
			}
		})
	}
}

func TestTransformURLArgs(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		wantArgs []string
		wantOK   bool
	}{
		{
			"PR URL with flags",
			[]string{"https://github.com/owner/repo/pull/42", "--approved", "--open"},
			[]string{"pr", "42", "--repo", "github.com/owner/repo", "--url", "https://github.com/owner/repo/pull/42", "--approved", "--open"},
			true,
		},
		{
			"Issue URL with flags",
			[]string{"https://github.com/owner/repo/issues/5", "--commented"},
			[]string{"issue", "5", "--repo", "github.com/owner/repo", "--url", "https://github.com/owner/repo/issues/5", "--commented"},
			true,
		},
		{
			"URL with preceding global flags",
			[]string{"--port", "8080", "https://github.com/owner/repo/pull/10", "--merged"},
			[]string{"--port", "8080", "pr", "10", "--repo", "github.com/owner/repo", "--url", "https://github.com/owner/repo/pull/10", "--merged"},
			true,
		},
		{
			"GHE URL preserves host",
			[]string{"https://ghe.example.com/org/project/pull/7", "--approved"},
			[]string{"pr", "7", "--repo", "ghe.example.com/org/project", "--url", "https://ghe.example.com/org/project/pull/7", "--approved"},
			true,
		},
		{
			"GHE workflow run URL preserves host",
			[]string{"https://ghe.example.com/org/project/actions/runs/99", "--failed"},
			[]string{"workflow", "99", "--repo", "ghe.example.com/org/project", "--url", "https://ghe.example.com/org/project/actions/runs/99", "--failed"},
			true,
		},
		{
			"Workflow run URL with flags",
			[]string{"https://github.com/owner/repo/actions/runs/23424874935", "--failed", "--open"},
			[]string{"workflow", "23424874935", "--repo", "github.com/owner/repo", "--url", "https://github.com/owner/repo/actions/runs/23424874935", "--failed", "--open"},
			true,
		},
		{
			"Discussion URL with flags",
			[]string{"https://github.com/owner/repo/discussions/7", "--answered", "--open"},
			[]string{"discussion", "7", "--repo", "github.com/owner/repo", "--url", "https://github.com/owner/repo/discussions/7", "--answered", "--open"},
			true,
		},
		{
			"Subcommand (not a URL)",
			[]string{"pr", "42", "--approved"},
			nil,
			false,
		},
		{
			"No args",
			[]string{},
			nil,
			false,
		},
		{
			"Boolean flag before URL",
			[]string{"--foreground", "https://github.com/owner/repo/pull/7", "--approved"},
			[]string{"--foreground", "pr", "7", "--repo", "github.com/owner/repo", "--url", "https://github.com/owner/repo/pull/7", "--approved"},
			true,
		},
		{
			"Same-type pr subcommand before URL",
			[]string{"pr", "https://github.com/owner/repo/pull/42", "--approved"},
			[]string{"pr", "42", "--repo", "github.com/owner/repo", "--url", "https://github.com/owner/repo/pull/42", "--approved"},
			true,
		},
		{
			"Same-type issue subcommand before URL",
			[]string{"issue", "https://github.com/owner/repo/issues/5", "--commented"},
			[]string{"issue", "5", "--repo", "github.com/owner/repo", "--url", "https://github.com/owner/repo/issues/5", "--commented"},
			true,
		},
		{
			"Same-type discussion subcommand before URL",
			[]string{"discussion", "https://github.com/owner/repo/discussions/7", "--answered"},
			[]string{"discussion", "7", "--repo", "github.com/owner/repo", "--url", "https://github.com/owner/repo/discussions/7", "--answered"},
			true,
		},
		{
			"Same-type workflow subcommand before URL",
			[]string{"workflow", "https://github.com/owner/repo/actions/runs/99", "--failed"},
			[]string{"workflow", "99", "--repo", "github.com/owner/repo", "--url", "https://github.com/owner/repo/actions/runs/99", "--failed"},
			true,
		},
		{
			"Subcommand, flag, then URL",
			[]string{"pr", "--approved", "https://github.com/owner/repo/pull/42"},
			[]string{"pr", "--approved", "42", "--repo", "github.com/owner/repo", "--url", "https://github.com/owner/repo/pull/42"},
			true,
		},
		{
			"Global flag with value before subcommand",
			[]string{"--port", "8080", "pr", "https://github.com/owner/repo/pull/10", "--merged"},
			[]string{"--port", "8080", "pr", "10", "--repo", "github.com/owner/repo", "--url", "https://github.com/owner/repo/pull/10", "--merged"},
			true,
		},
		{
			"GHE URL after pr subcommand",
			[]string{"pr", "https://ghe.example.com/org/project/pull/7"},
			[]string{"pr", "7", "--repo", "ghe.example.com/org/project", "--url", "https://ghe.example.com/org/project/pull/7"},
			true,
		},
		{
			"Flag value equal to subcommand name, no subcommand",
			[]string{"--ignore-user", "pr", "https://github.com/o/r/pull/1", "--approved"},
			[]string{"--ignore-user", "pr", "pr", "1", "--repo", "github.com/o/r", "--url", "https://github.com/o/r/pull/1", "--approved"},
			true,
		},
		{
			"Flag value equal to other subcommand name, no subcommand",
			[]string{"--ignore-user", "issue", "https://github.com/o/r/pull/1"},
			[]string{"--ignore-user", "issue", "pr", "1", "--repo", "github.com/o/r", "--url", "https://github.com/o/r/pull/1"},
			true,
		},
		{
			"Flag value equal to subcommand name before real subcommand",
			[]string{"--ignore-user", "issue", "pr", "https://github.com/o/r/pull/1"},
			[]string{"--ignore-user", "issue", "pr", "1", "--repo", "github.com/o/r", "--url", "https://github.com/o/r/pull/1"},
			true,
		},
		{
			"URL as value of a value-taking flag is not rewritten",
			[]string{"pr", "42", "--ignore-user", "https://github.com/other/project/pull/7", "--approved"},
			nil,
			false,
		},
		{
			"URL as flag value is skipped, positional URL is used",
			[]string{"--ignore-user", "https://github.com/x/y/pull/7", "https://github.com/o/r/pull/1"},
			[]string{"--ignore-user", "https://github.com/x/y/pull/7", "pr", "1", "--repo", "github.com/o/r", "--url", "https://github.com/o/r/pull/1"},
			true,
		},
		{
			"Delimiter before URL keeps number after it",
			[]string{"pr", "--approved", "--", "https://github.com/o/r/pull/42"},
			[]string{"pr", "--approved", "--repo", "github.com/o/r", "--url", "https://github.com/o/r/pull/42", "--", "42"},
			true,
		},
		{
			"Delimiter before URL without subcommand",
			[]string{"--", "https://github.com/o/r/pull/42"},
			[]string{"pr", "--repo", "github.com/o/r", "--url", "https://github.com/o/r/pull/42", "--", "42"},
			true,
		},
		{
			"Global flag and delimiter before URL",
			[]string{"--port", "8080", "--", "https://github.com/o/r/pull/10"},
			[]string{"--port", "8080", "pr", "--repo", "github.com/o/r", "--url", "https://github.com/o/r/pull/10", "--", "10"},
			true,
		},
		{
			"Only flags",
			[]string{"--foreground"},
			nil,
			false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok, err := transformURLArgs(tt.args)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if ok != tt.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tt.wantOK)
			}
			if !ok {
				return
			}
			if len(got) != len(tt.wantArgs) {
				t.Fatalf("args = %v, want %v", got, tt.wantArgs)
			}
			for i := range got {
				if got[i] != tt.wantArgs[i] {
					t.Errorf("args[%d] = %q, want %q", i, got[i], tt.wantArgs[i])
				}
			}
		})
	}
}

func TestTransformURLArgsGitHubComIgnoresGHHost(t *testing.T) {
	t.Setenv("GH_HOST", "ghe.example.com")
	got, ok, err := transformURLArgs([]string{"https://github.com/o/r/pull/1"})
	if err != nil || !ok || got[3] != "github.com/o/r" {
		t.Errorf("got %v", got)
	}
}

func TestTransformURLArgsSubcommandEquivalence(t *testing.T) {
	urls := map[string]string{
		"pr":         "https://github.com/owner/repo/pull/42",
		"issue":      "https://github.com/owner/repo/issues/5",
		"discussion": "https://github.com/owner/repo/discussions/7",
		"workflow":   "https://github.com/owner/repo/actions/runs/99",
	}
	for sub, u := range urls {
		t.Run(sub, func(t *testing.T) {
			with, ok, err := transformURLArgs([]string{sub, u, "--x"})
			if err != nil || !ok {
				t.Fatalf("with subcommand: ok=%v err=%v", ok, err)
			}
			without, ok, err := transformURLArgs([]string{u, "--x"})
			if err != nil || !ok {
				t.Fatalf("without subcommand: ok=%v err=%v", ok, err)
			}
			if !slices.Equal(with, without) {
				t.Errorf("with = %v, without = %v", with, without)
			}
			withDash, _, _ := transformURLArgs([]string{sub, "--", u})
			withoutDash, _, _ := transformURLArgs([]string{"--", u})
			if !slices.Equal(withDash, withoutDash) {
				t.Errorf("with -- = %v, without = %v", withDash, withoutDash)
			}
		})
	}
}

func TestTransformURLArgsMismatchedSubcommand(t *testing.T) {
	tests := []struct {
		name string
		args []string
		sub  string
	}{
		{"issue with PR URL", []string{"issue", "https://github.com/owner/repo/pull/42"}, "issue"},
		{"pr with workflow URL", []string{"pr", "https://github.com/owner/repo/actions/runs/99"}, "pr"},
		{"workflow with issue URL", []string{"workflow", "https://github.com/owner/repo/issues/5"}, "workflow"},
		{"discussion with PR URL", []string{"discussion", "https://github.com/owner/repo/pull/42"}, "discussion"},
		{"issue with delimiter and PR URL", []string{"issue", "--", "https://github.com/owner/repo/pull/42"}, "issue"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok, err := transformURLArgs(tt.args)
			if err == nil {
				t.Fatal("expected error")
			}
			if ok || got != nil {
				t.Errorf("got %v, ok=%v, want nil,false", got, ok)
			}
			if !strings.Contains(err.Error(), strconv.Quote(tt.sub)) {
				t.Errorf("error %q does not name subcommand %q", err, tt.sub)
			}
		})
	}
}
