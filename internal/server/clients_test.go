package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-github/v83/github"

	"github.com/k1LoW/gh-wait/internal/checker"
	"github.com/k1LoW/gh-wait/internal/rule"
)

type stubChecker struct {
	checker.Checker
	host string
}

func TestCheckerPoolPerHost(t *testing.T) {
	var created []string
	fail := map[string]bool{"broken.example.com": true}
	p := newCheckerPool(context.Background(), "GitHub.com", func(_ context.Context, host string, isDefault bool) (checkerSet, error) {
		created = append(created, host)
		if fail[host] {
			return nil, errors.New("no credentials")
		}
		if isDefault != (host == "github.com") {
			t.Errorf("isDefault = %v for host %q", isDefault, host)
		}
		return checkerSet{"pr": &stubChecker{host: host}}, nil
	})
	tests := []struct {
		rule     *rule.WatchRule
		wantHost string
	}{
		{&rule.WatchRule{Type: "pr"}, "github.com"},
		{&rule.WatchRule{Type: "pr", Host: "github.com"}, "github.com"},
		{&rule.WatchRule{Type: "pr", Host: "ghe.example.com"}, "ghe.example.com"},
		{&rule.WatchRule{Type: "pr", Host: "GHE.example.com"}, "ghe.example.com"},
	}
	for _, tt := range tests {
		c, err := p.checkerFor(tt.rule)
		if err != nil {
			t.Fatalf("checkerFor(%q): %v", tt.rule.Host, err)
		}
		sc, ok := c.(*stubChecker)
		if !ok {
			t.Fatalf("unexpected checker type %T", c)
		}
		if got := sc.host; got != tt.wantHost {
			t.Errorf("checkerFor(%q) host = %q, want %q", tt.rule.Host, got, tt.wantHost)
		}
	}
	if len(created) != 2 {
		t.Errorf("checker sets should be cached per host, created = %v", created)
	}

	if _, err := p.checkerFor(&rule.WatchRule{Type: "issue"}); err == nil {
		t.Error("expected error for unknown rule type")
	}

	// Failures are not cached.
	for range 2 {
		if _, err := p.checkerFor(&rule.WatchRule{Type: "pr", Host: "broken.example.com"}); err == nil {
			t.Error("expected error for host without credentials")
		}
	}
	if n := len(created); n != 4 {
		t.Errorf("failed host should be retried, created = %v", created)
	}
}

func TestCheckerPoolLegacyRuleUsesDefaultHost(t *testing.T) {
	p := newCheckerPool(context.Background(), "ghe.example.com", func(_ context.Context, host string, isDefault bool) (checkerSet, error) {
		return checkerSet{"pr": &stubChecker{host: host}}, nil
	})
	if got := p.hostFor(&rule.WatchRule{Type: "pr"}); got != "ghe.example.com" {
		t.Errorf("legacy rule without host should use default host, got %q", got)
	}
}

func TestCheckerPoolSlowHostDoesNotBlockOthers(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{})
	p := newCheckerPool(context.Background(), "github.com", func(_ context.Context, host string, _ bool) (checkerSet, error) {
		if host == "slow.example.com" {
			close(started)
			<-release
		}
		return checkerSet{"pr": &stubChecker{host: host}}, nil
	})

	slowDone := make(chan error, 1)
	go func() {
		_, err := p.checkerFor(&rule.WatchRule{Type: "pr", Host: "slow.example.com"})
		slowDone <- err
	}()
	<-started

	fastDone := make(chan error, 1)
	go func() {
		_, err := p.checkerFor(&rule.WatchRule{Type: "pr", Host: "github.com"})
		fastDone <- err
	}()
	select {
	case err := <-fastDone:
		if err != nil {
			t.Fatalf("checkerFor(github.com): %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("check on github.com waited for slow.example.com")
	}

	close(release)
	if err := <-slowDone; err != nil {
		t.Fatalf("checkerFor(slow.example.com): %v", err)
	}
}

func TestCheckerPoolBuildsWithPoolContext(t *testing.T) {
	type key struct{}
	poolCtx := context.WithValue(context.Background(), key{}, "pool")
	var got any
	p := newCheckerPool(poolCtx, "github.com", func(ctx context.Context, host string, _ bool) (checkerSet, error) {
		got = ctx.Value(key{})
		return checkerSet{"pr": &stubChecker{host: host}}, nil
	})
	if _, err := p.checkerFor(&rule.WatchRule{Type: "pr", Host: "ghe.example.com"}); err != nil {
		t.Fatal(err)
	}
	if got != "pool" {
		t.Errorf("checker set should be built with the pool's context, got value %v", got)
	}
}

// isolateGHAuth makes go-gh see only the credentials a test sets.
func isolateGHAuth(t *testing.T) {
	t.Helper()
	for _, k := range []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN", "GITHUB_API_URL", "GITHUB_GRAPHQL_URL", "GH_HOST"} {
		t.Setenv(k, "")
	}
	t.Setenv("GH_PATH", filepath.Join(t.TempDir(), "no-gh"))
}

func TestClientConfig(t *testing.T) {
	tests := []struct {
		name      string
		env       map[string]string
		host      string
		isDefault bool
		wantToken string
		wantV3    string
		wantV4    string
		wantErr   bool
	}{
		{
			name:      "github.com default leaves the token to go-github-client",
			env:       map[string]string{"GH_HOST": "github.com", "GH_TOKEN": "gh-token"},
			host:      "github.com",
			isDefault: true,
			wantV3:    "https://api.github.com",
			wantV4:    "https://api.github.com/graphql",
		},
		{
			name:      "github.com default honors GITHUB_API_URL",
			env:       map[string]string{"GH_HOST": "github.com", "GITHUB_API_URL": "https://ghes.example.com/api/v3", "GITHUB_GRAPHQL_URL": "https://ghes.example.com/api/graphql"},
			host:      "github.com",
			isDefault: true,
			wantV3:    "https://ghes.example.com/api/v3",
			wantV4:    "https://ghes.example.com/api/graphql",
		},
		{
			name:      "ghe.com default uses the tenancy endpoints",
			env:       map[string]string{"GH_HOST": "tenant.ghe.com", "GH_TOKEN": "tenant-token"},
			host:      "tenant.ghe.com",
			isDefault: true,
			wantToken: "tenant-token",
			wantV3:    "https://api.tenant.ghe.com",
			wantV4:    "https://api.tenant.ghe.com/graphql",
		},
		{
			name:      "GHES default",
			env:       map[string]string{"GH_HOST": "ghe.example.com", "GH_ENTERPRISE_TOKEN": "ghes-token"},
			host:      "ghe.example.com",
			isDefault: true,
			wantToken: "ghes-token",
			wantV3:    "https://ghe.example.com/api/v3",
			wantV4:    "https://ghe.example.com/api/graphql",
		},
		{
			name:      "default host without a token is left to GitHub App credentials",
			env:       map[string]string{"GH_HOST": "nocreds.invalid"},
			host:      "nocreds.invalid",
			isDefault: true,
			wantV3:    "https://nocreds.invalid/api/v3",
			wantV4:    "https://nocreds.invalid/api/graphql",
		},
		{
			name:      "ghe.com non-default host",
			env:       map[string]string{"GH_TOKEN": "tenant-token"},
			host:      "tenant.ghe.com",
			wantToken: "tenant-token",
			wantV3:    "https://api.tenant.ghe.com",
			wantV4:    "https://api.tenant.ghe.com/graphql",
		},
		{
			name:      "GHES non-default host",
			env:       map[string]string{"GH_ENTERPRISE_TOKEN": "ghes-token"},
			host:      "ghe.example.com",
			wantToken: "ghes-token",
			wantV3:    "https://ghe.example.com/api/v3",
			wantV4:    "https://ghe.example.com/api/graphql",
		},
		{
			name:    "non-default host without a token",
			host:    "nocreds.invalid",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolateGHAuth(t)
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			token, v3, v4, err := clientConfig(tt.host, tt.isDefault)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected an error")
				}
				if !strings.Contains(err.Error(), "gh auth login --hostname "+tt.host) {
					t.Errorf("error should tell how to log in, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if token != tt.wantToken || v3 != tt.wantV3 || v4 != tt.wantV4 {
				t.Errorf("clientConfig(%q, %v) = (%q, %q, %q), want (%q, %q, %q)", tt.host, tt.isDefault, token, v3, v4, tt.wantToken, tt.wantV3, tt.wantV4)
			}
		})
	}
}

func TestSelfFilterUnsupported(t *testing.T) {
	status := func(code int) error {
		return &github.ErrorResponse{Response: &http.Response{StatusCode: code}}
	}
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"forbidden for an installation token", status(http.StatusForbidden), true},
		{"not found, wrapped", fmt.Errorf("wrapped: %w", status(http.StatusNotFound)), true},
		{"unauthorized", status(http.StatusUnauthorized), false},
		{"server error", status(http.StatusBadGateway), false},
		{"rate limited", &github.RateLimitError{Response: &http.Response{StatusCode: http.StatusForbidden}}, false},
		{"canceled", context.Canceled, false},
		{"network", errors.New("dial tcp: connection refused"), false},
	}
	for _, tt := range tests {
		if got := selfFilterUnsupported(tt.err); got != tt.want {
			t.Errorf("%s: selfFilterUnsupported = %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestAPIEndpoints(t *testing.T) {
	tests := []struct {
		host   string
		wantV3 string
		wantV4 string
	}{
		{"github.com", "https://api.github.com", "https://api.github.com/graphql"},
		{"ghe.example.com", "https://ghe.example.com/api/v3", "https://ghe.example.com/api/graphql"},
		{"tenant.ghe.com", "https://api.tenant.ghe.com", "https://api.tenant.ghe.com/graphql"},
	}
	for _, tt := range tests {
		v3, v4 := apiEndpoints(tt.host)
		if v3 != tt.wantV3 || v4 != tt.wantV4 {
			t.Errorf("apiEndpoints(%q) = (%q, %q), want (%q, %q)", tt.host, v3, v4, tt.wantV3, tt.wantV4)
		}
	}
}
