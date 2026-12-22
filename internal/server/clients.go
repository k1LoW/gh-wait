package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/cli/go-gh/v2/pkg/auth"
	"github.com/cli/go-gh/v2/pkg/config"
	"github.com/google/go-github/v83/github"
	"github.com/k1LoW/gh-wait/internal/checker"
	"github.com/k1LoW/gh-wait/internal/rule"
	factory "github.com/k1LoW/go-github-client/v83/factory"
	"github.com/shurcooL/githubv4"
	"gopkg.in/yaml.v3"
)

// checkerSet maps a rule type ("pr", "issue", ...) to its checker.
type checkerSet map[string]checker.Checker

// checkerPool lazily builds and caches one checkerSet per GitHub host, so a
// single server can watch rules on github.com and GitHub Enterprise hosts at
// the same time.
type checkerPool struct {
	// ctx outlives any single rule, so removing the rule whose check first
	// needs a host does not fail the set other rules share.
	ctx         context.Context
	mu          sync.Mutex
	defaultHost string
	hosts       map[string]*hostCheckers
	newSet      func(ctx context.Context, host string, isDefault bool) (checkerSet, error)
}

// hostCheckers holds the checkerSet of one host. Its own lock lets a slow
// host build its set without blocking checks on other hosts.
type hostCheckers struct {
	mu  sync.Mutex
	set checkerSet
}

func newCheckerPool(ctx context.Context, defaultHost string, newSet func(ctx context.Context, host string, isDefault bool) (checkerSet, error)) *checkerPool {
	return &checkerPool{
		ctx:         ctx,
		defaultHost: rule.NormalizeHost(defaultHost),
		hosts:       make(map[string]*hostCheckers),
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
func (p *checkerPool) set(host string) (checkerSet, error) {
	p.mu.Lock()
	h, ok := p.hosts[host]
	if !ok {
		h = &hostCheckers{}
		p.hosts[host] = h
	}
	p.mu.Unlock()

	h.mu.Lock()
	defer h.mu.Unlock()
	if h.set != nil {
		return h.set, nil
	}
	s, err := p.newSet(p.ctx, host, host == p.defaultHost)
	if err != nil {
		return nil, err
	}
	h.set = s
	return s, nil
}

// checkerFor returns the checker for the rule's type on the rule's host.
func (p *checkerPool) checkerFor(r *rule.WatchRule) (checker.Checker, error) {
	s, err := p.set(p.hostFor(r))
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

// clientConfig returns the token and API endpoints for host. The token may
// be empty only for the default host, where go-github-client then falls back
// to GitHub App credentials.
func clientConfig(host string, isDefault bool) (token, v3ep, v4ep string, err error) {
	if isDefault {
		// go-github-client resolves only gh's default host, and for
		// github.com it also honors GITHUB_API_URL and GITHUB_GRAPHQL_URL.
		_, v3ep, _, v4ep = factory.GetTokenAndEndpoints()
	} else {
		v3ep, v4ep = apiEndpoints(host)
	}
	token = resolveToken(host, "")
	if actionsHost(host) {
		// On GitHub Actions the runner's GitHub Enterprise host is configured
		// by GITHUB_API_URL rather than by gh's own config. Read the variables
		// directly, because go-github-client ignores them unless its own
		// default host is github.com.
		v3ep = strings.TrimSuffix(os.Getenv("GITHUB_API_URL"), "/")
		if gql := os.Getenv("GITHUB_GRAPHQL_URL"); gql != "" {
			v4ep = strings.TrimSuffix(gql, "/")
		}
	}
	if token == "" && !isDefault {
		return "", "", "", fmt.Errorf("no credentials found for %s (run `gh auth login --hostname %s`)", host, host)
	}
	return token, v3ep, v4ep, nil
}

// resolveToken returns the token gh has for host right now, for user or,
// when user is empty, for gh's active account. For an expiring token, gh
// refreshes it before returning it.
//
// config.Reload is not used to refresh go-gh's cache. A fresh host-level
// oauth_token belongs to gh's active account, so a pinned source would follow
// `gh auth switch` while the checkers keep filtering the pinned login as self.
func resolveToken(host, user string) string {
	envOrConfig, source := auth.TokenFromEnvOrConfig(host)
	// A config value comes from go-gh's process-wide cache, which config.Read
	// loads only once, so a token gh has since replaced in hosts.yml would be
	// used until restart. gh reads the current file on every run.
	if envOrConfig != "" && source != "oauth_token" {
		return envOrConfig
	}
	var token string
	if user == "" {
		token = tokenFromGH(host, "")
		if token == "" {
			token = envOrConfig
		}
	} else {
		token = tokenForPinnedUser(host, user)
	}
	if token == "" && actionsHost(host) {
		token = os.Getenv("GITHUB_TOKEN")
	}
	return token
}

// tokenForPinnedUser returns the token of user, which must not follow
// `gh auth switch`. The host-level oauth_token is used only while user is gh's
// active account, which hosts.yml names in the host-level "user" key.
//
// For the active account `gh auth token` without --user is asked first,
// because it reads hosts.yml before the keyring. With --user gh reads the
// keyring first, so a leftover keyring entry from an earlier secure-storage
// login would shadow the current hosts.yml token. --user also fails for a
// hosts.yml that has no users map (written before gh supported multiple
// accounts).
func tokenForPinnedUser(host, user string) string {
	login, cfgToken := activeFromHostsFile(host)
	if login != user {
		return tokenFromGH(host, user)
	}
	if token := tokenFromGH(host, ""); token != "" {
		return token
	}
	if token := tokenFromGH(host, user); token != "" {
		return token
	}
	return cfgToken
}

// activeFromHostsFile reads the active login and its token for host from
// hosts.yml as it is now. config.Read is not used because it loads the file
// only once per process, and config.ReadFromString expects the "hosts" key
// that the file itself does not have.
func activeFromHostsFile(host string) (login, token string) {
	b, err := os.ReadFile(filepath.Join(config.ConfigDir(), "hosts.yml")) //nolint:gosec
	if err != nil {
		return "", ""
	}
	var hosts map[string]struct {
		User       string `yaml:"user"`
		OAuthToken string `yaml:"oauth_token"`
	}
	if err := yaml.Unmarshal(b, &hosts); err != nil {
		return "", ""
	}
	return hosts[host].User, hosts[host].OAuthToken
}

// tokenFromGH runs `gh auth token` for host, and for user when it is not
// empty. It returns "" when gh is not found or has no token.
func tokenFromGH(host, user string) string {
	ghExe := os.Getenv("GH_PATH")
	if ghExe == "" {
		p, err := exec.LookPath("gh")
		if err != nil {
			return ""
		}
		ghExe = p
	}
	// --secure-storage is not passed: with it gh reads only the keyring and
	// never sees a token kept in hosts.yml.
	args := []string{"auth", "token", "--hostname", host}
	if user != "" {
		args = append(args, "--user", user)
	}
	out, err := exec.Command(ghExe, args...).Output() //nolint:gosec
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// actionsHost reports whether host is the GitHub Enterprise host that
// GITHUB_API_URL points to.
func actionsHost(host string) bool {
	api := os.Getenv("GITHUB_API_URL")
	if api == "" {
		return false
	}
	u, err := url.Parse(api)
	if err != nil || u.Host == "" {
		return false
	}
	h := strings.ToLower(u.Host)
	if rule.IsDefaultHost(h) {
		return false
	}
	// Only *.ghe.com serves its API from an api. subdomain; on GHES
	// api.<host> is a different host.
	return h == host || (auth.IsTenancy(host) && h == "api."+host)
}

// selfFilterUnsupported reports whether a failed lookup of the authenticated
// user will keep failing, as it does for GitHub App installation tokens
// (403 or 404 that GitHub itself sent). Anything else is worth retrying
// before giving up self-filtering for a host: 401 (caching would keep the
// rejected token until restart, even after `gh auth login`), 5xx, and 4xx
// that gateways and proxies in front of GitHub Enterprise Server return
// (408, 407, 429, or a 403 without a GitHub error message).
func selfFilterUnsupported(err error) bool {
	var er *github.ErrorResponse
	if !errors.As(err, &er) || er.Response == nil {
		return false
	}
	switch er.Response.StatusCode {
	case http.StatusForbidden, http.StatusNotFound:
		if er.Message == "" {
			return false
		}
		// A JSON body alone does not prove the answer came from GitHub: a
		// gateway can return {"message":"Forbidden"} during an outage. The
		// request ID header proves the origin, and the known installation
		// token message is trusted even if a gateway strips headers, because
		// wrongly retrying it would fail every check on the host.
		return er.Response.Header.Get(github.HeaderRequestID) != "" ||
			er.Message == "Resource not accessible by integration"
	}
	return false
}

// newGitHubCheckerSet builds the checkers for host using the credentials gh
// has for it.
func newGitHubCheckerSet(ctx context.Context, host string, isDefault bool) (checkerSet, error) {
	token, v3ep, v4ep, err := clientConfig(host, isDefault)
	if err != nil {
		return nil, err
	}
	var src *tokenSource
	if token != "" {
		src = newTokenSource(token, func(user string) string {
			t := resolveToken(host, user)
			if t == "" {
				slog.Warn("no token found, keeping the previous one", "host", host, "user", user, "hint", "run `gh auth login --hostname "+host+"`")
			}
			return t
		})
	}
	return buildCheckerSet(ctx, host, src, v3ep, v4ep)
}

// buildCheckerSet builds the checkers for host from explicit credentials and
// endpoints. A nil src leaves authentication to go-github-client, which falls
// back to GitHub App credentials.
func buildCheckerSet(ctx context.Context, host string, src *tokenSource, v3ep, v4ep string) (checkerSet, error) {
	opts := []factory.Option{factory.Endpoint(v3ep)}
	if src != nil {
		opts = append(opts, factory.HTTPClient(newTokenHTTPClient(src)))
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
		if src != nil {
			src.pin(currentUser)
		}
	} else if selfFilterUnsupported(err) {
		slog.Warn("failed to get authenticated user, self-filtering disabled", "host", host, "error", err)
	} else {
		return nil, fmt.Errorf("failed to get authenticated user for %s: %w", host, err)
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
