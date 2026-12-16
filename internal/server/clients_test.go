package server

import (
	"context"
	"errors"
	"testing"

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
	p := newCheckerPool("GitHub.com", func(_ context.Context, host string, isDefault bool) (checkerSet, error) {
		created = append(created, host)
		if fail[host] {
			return nil, errors.New("no credentials")
		}
		if isDefault != (host == "github.com") {
			t.Errorf("isDefault = %v for host %q", isDefault, host)
		}
		return checkerSet{"pr": &stubChecker{host: host}}, nil
	})
	ctx := context.Background()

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
		c, err := p.checkerFor(ctx, tt.rule)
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

	if _, err := p.checkerFor(ctx, &rule.WatchRule{Type: "issue"}); err == nil {
		t.Error("expected error for unknown rule type")
	}

	// Failures are not cached.
	for range 2 {
		if _, err := p.checkerFor(ctx, &rule.WatchRule{Type: "pr", Host: "broken.example.com"}); err == nil {
			t.Error("expected error for host without credentials")
		}
	}
	if n := len(created); n != 4 {
		t.Errorf("failed host should be retried, created = %v", created)
	}
}

func TestCheckerPoolDefaultHostFromGHHost(t *testing.T) {
	p := newCheckerPool("ghe.example.com", func(_ context.Context, host string, isDefault bool) (checkerSet, error) {
		return checkerSet{"pr": &stubChecker{host: host}}, nil
	})
	if got := p.hostFor(&rule.WatchRule{Type: "pr"}); got != "ghe.example.com" {
		t.Errorf("legacy rule without host should use default host, got %q", got)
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
