package server

import (
	"context"
	"fmt"
	"log/slog"
	"sync"

	"github.com/cli/go-gh/v2/pkg/auth"
	"github.com/k1LoW/gh-wait/internal/checker"
	"github.com/k1LoW/gh-wait/internal/rule"
	factory "github.com/k1LoW/go-github-client/v83/factory"
	"github.com/shurcooL/githubv4"
)

// checkerSet maps a rule type ("pr", "issue", ...) to its checker.
type checkerSet map[string]checker.Checker

// checkerPool lazily builds and caches one checkerSet per GitHub host, so a
// single server can watch rules on github.com and GitHub Enterprise hosts at
// the same time.
type checkerPool struct {
	mu          sync.Mutex
	defaultHost string
	sets        map[string]checkerSet
	newSet      func(ctx context.Context, host string, isDefault bool) (checkerSet, error)
}

func newCheckerPool(defaultHost string, newSet func(ctx context.Context, host string, isDefault bool) (checkerSet, error)) *checkerPool {
	return &checkerPool{
		defaultHost: rule.NormalizeHost(defaultHost),
		sets:        make(map[string]checkerSet),
		newSet:      newSet,
	}
}

// hostFor returns the host a rule targets. Rules without a host (created
// before host support) use the server's default host, as before.
func (p *checkerPool) hostFor(r *rule.WatchRule) string {
	if h := rule.NormalizeHost(r.Host); h != "" {
		return h
	}
	return p.defaultHost
}

// set returns the checkerSet for host, creating it on first use. Failures
// are not cached, so a later check retries (e.g. after `gh auth login`).
func (p *checkerPool) set(ctx context.Context, host string) (checkerSet, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if s, ok := p.sets[host]; ok {
		return s, nil
	}
	s, err := p.newSet(ctx, host, host == p.defaultHost)
	if err != nil {
		return nil, err
	}
	p.sets[host] = s
	return s, nil
}

// checkerFor returns the checker for the rule's type on the rule's host.
func (p *checkerPool) checkerFor(ctx context.Context, r *rule.WatchRule) (checker.Checker, error) {
	host := p.hostFor(r)
	s, err := p.set(ctx, host)
	if err != nil {
		return nil, err
	}
	c, ok := s[r.Type]
	if !ok {
		return nil, fmt.Errorf("unknown rule type %q", r.Type)
	}
	return c, nil
}

// apiEndpoints returns the REST and GraphQL endpoints for host.
func apiEndpoints(host string) (v3ep, v4ep string) {
	switch {
	case rule.IsDefaultHost(host):
		return "https://api.github.com", "https://api.github.com/graphql"
	case auth.IsTenancy(host):
		// GitHub Enterprise Cloud with data residency (*.ghe.com)
		return fmt.Sprintf("https://api.%s", host), fmt.Sprintf("https://api.%s/graphql", host)
	default:
		// GitHub Enterprise Server
		return fmt.Sprintf("https://%s/api/v3", host), fmt.Sprintf("https://%s/api/graphql", host)
	}
}

// newGitHubCheckerSet builds the checkers for host using the credentials gh
// has for it. The default host keeps using go-github-client's environment
// resolution (GH_HOST, GITHUB_API_URL, GitHub App credentials, ...).
func newGitHubCheckerSet(ctx context.Context, host string, isDefault bool) (checkerSet, error) {
	var (
		opts []factory.Option
		v4ep string
	)
	if isDefault {
		_, _, _, v4ep = factory.GetTokenAndEndpoints()
	} else {
		token, _ := auth.TokenForHost(host)
		if token == "" {
			return nil, fmt.Errorf("no credentials found for %s (run `gh auth login --hostname %s`)", host, host)
		}
		var v3ep string
		v3ep, v4ep = apiEndpoints(host)
		opts = append(opts, factory.Token(token), factory.Endpoint(v3ep))
	}

	ghClient, err := factory.NewGithubClient(opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create GitHub client for %s: %w", host, err)
	}

	// Get current authenticated user to ignore self-triggered events
	var currentUser string
	if u, _, err := ghClient.Users.Get(ctx, ""); err == nil {
		currentUser = u.GetLogin()
		slog.Info("authenticated user", "host", host, "login", currentUser)
	} else {
		slog.Warn("failed to get authenticated user, self-filtering disabled", "host", host, "error", err)
	}

	var v4Client *githubv4.Client
	if v4ep == "https://api.github.com/graphql" || v4ep == "" {
		v4Client = githubv4.NewClient(ghClient.Client())
	} else {
		v4Client = githubv4.NewEnterpriseClient(v4ep, ghClient.Client())
	}

	return checkerSet{
		"pr":         checker.NewPRChecker(ghClient, currentUser),
		"issue":      checker.NewIssueChecker(ghClient, currentUser),
		"workflow":   checker.NewWorkflowChecker(ghClient, currentUser),
		"discussion": checker.NewDiscussionChecker(v4Client, currentUser),
	}, nil
}
