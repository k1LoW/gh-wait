package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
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

	// Failures are retried after the retry interval.
	clock := &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	p.now = clock.now
	for range 2 {
		if _, err := p.checkerFor(&rule.WatchRule{Type: "pr", Host: "broken.example.com"}); err == nil {
			t.Error("expected error for host without credentials")
		}
	}
	if n := len(created); n != 3 {
		t.Errorf("failed host should back off, created = %v", created)
	}
	clock.advance(checkerBuildRetryInterval)
	if _, err := p.checkerFor(&rule.WatchRule{Type: "pr", Host: "broken.example.com"}); err == nil {
		t.Error("expected error for host without credentials")
	}
	if n := len(created); n != 4 {
		t.Errorf("failed host should be retried after the interval, created = %v", created)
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
	t.Setenv("GH_CONFIG_DIR", t.TempDir())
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
			name:      "github.com default",
			env:       map[string]string{"GH_HOST": "github.com", "GH_TOKEN": "gh-token"},
			host:      "github.com",
			isDefault: true,
			wantToken: "gh-token",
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
		{"forbidden for an installation token", &github.ErrorResponse{Response: &http.Response{StatusCode: http.StatusForbidden}, Message: "Resource not accessible by integration"}, true},
		{"not found, wrapped", fmt.Errorf("wrapped: %w", &github.ErrorResponse{Response: &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{github.HeaderRequestID: {"abc"}}}, Message: "Not Found"}), true},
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

func TestClientConfigActionsHost(t *testing.T) {
	isolateGHAuth(t)
	t.Setenv("GITHUB_API_URL", "https://ghes.example.com/api/v3")
	t.Setenv("GITHUB_GRAPHQL_URL", "https://ghes.example.com/api/graphql")
	t.Setenv("GITHUB_TOKEN", "ghs_actions")

	token, v3, v4, err := clientConfig("ghes.example.com", false)
	if err != nil {
		t.Fatal(err)
	}
	if token != "ghs_actions" || v3 != "https://ghes.example.com/api/v3" || v4 != "https://ghes.example.com/api/graphql" {
		t.Errorf("got (%q, %q, %q)", token, v3, v4)
	}

	if _, _, _, err := clientConfig("other.example.com", false); err == nil {
		t.Error("a host other than GITHUB_API_URL's should still need credentials")
	}
}

func TestSelfFilterUnsupportedTransient(t *testing.T) {
	for _, code := range []int{http.StatusTooManyRequests, http.StatusRequestTimeout, http.StatusProxyAuthRequired, http.StatusBadGateway, http.StatusUnauthorized} {
		err := &github.ErrorResponse{Response: &http.Response{StatusCode: code}, Message: "x"}
		if selfFilterUnsupported(err) {
			t.Errorf("status %d should be retried", code)
		}
	}
	// A JSON 403 from a proxy has a message but no GitHub request ID.
	if selfFilterUnsupported(&github.ErrorResponse{Response: &http.Response{StatusCode: http.StatusForbidden}, Message: "Forbidden"}) {
		t.Error("403 from a proxy should be retried")
	}
	if !selfFilterUnsupported(&github.ErrorResponse{Response: &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{github.HeaderRequestID: {"abc"}}}, Message: "Forbidden"}) {
		t.Error("403 from GitHub should be permanent")
	}
	// A 403 from a proxy has no GitHub error message.
	if selfFilterUnsupported(&github.ErrorResponse{Response: &http.Response{StatusCode: http.StatusForbidden}}) {
		t.Error("403 without a GitHub message should be retried")
	}
}

func userServer(t *testing.T, statuses ...int) (*httptest.Server, *int32) {
	t.Helper()
	var calls int32
	var auths []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := int(atomic.AddInt32(&calls, 1))
		mu.Lock()
		auths = append(auths, r.Header.Get("Authorization"))
		mu.Unlock()
		if r.URL.Path != "/user" {
			http.NotFound(w, r)
			return
		}
		if n <= len(statuses) {
			w.WriteHeader(statuses[n-1])
			return
		}
		fmt.Fprint(w, `{"login":"me"}`)
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func TestBuildCheckerSetUsesEndpointAndToken(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		fmt.Fprint(w, `{"login":"me"}`)
	}))
	defer srv.Close()

	set, err := buildCheckerSet(context.Background(), "ghe.example.com", staticTokenSource("secret"), srv.URL+"/", srv.URL+"/graphql")
	if err != nil {
		t.Fatal(err)
	}
	if gotAuth != "token secret" && gotAuth != "Bearer secret" {
		t.Errorf("Authorization = %q, the token was not sent to the endpoint", gotAuth)
	}
	for _, typ := range []string{"pr", "issue", "workflow", "discussion"} {
		if set[typ] == nil {
			t.Errorf("missing checker %q", typ)
		}
	}
}

func TestBuildCheckerSetRetriesTransientUserFailure(t *testing.T) {
	srv, calls := userServer(t, http.StatusTooManyRequests)
	pool := newCheckerPool(context.Background(), "ghe.example.com", func(ctx context.Context, host string, _ bool) (checkerSet, error) {
		return buildCheckerSet(ctx, host, staticTokenSource("secret"), srv.URL+"/", srv.URL+"/graphql")
	})
	clock := &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	pool.now = clock.now
	if _, err := pool.set("ghe.example.com"); err == nil {
		t.Fatal("expected the transient failure to be reported")
	}
	if _, err := pool.set("ghe.example.com"); err == nil {
		t.Fatal("expected the failure to be remembered within the retry interval")
	}
	if atomic.LoadInt32(calls) != 1 {
		t.Errorf("/user calls = %d, want 1 during backoff", *calls)
	}
	clock.advance(checkerBuildRetryInterval)
	if _, err := pool.set("ghe.example.com"); err != nil {
		t.Fatal(err)
	}
	if atomic.LoadInt32(calls) != 2 {
		t.Errorf("/user calls = %d, want 2", *calls)
	}
}

func TestBuildCheckerSetPermanentUserFailureDisablesSelfFilter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"message":"Resource not accessible by integration"}`)
	}))
	defer srv.Close()
	if _, err := buildCheckerSet(context.Background(), "ghe.example.com", staticTokenSource("secret"), srv.URL+"/", srv.URL+"/graphql"); err != nil {
		t.Fatalf("an installation token must still build a set: %v", err)
	}
}

func TestNewGitHubCheckerSet(t *testing.T) {
	t.Run("non-default host without a token", func(t *testing.T) {
		isolateGHAuth(t)
		_, err := newGitHubCheckerSet(context.Background(), "nocreds.invalid", false)
		if err == nil || !strings.Contains(err.Error(), "no credentials found for nocreds.invalid") {
			t.Errorf("got %v", err)
		}
	})
	t.Run("default host uses GITHUB_API_URL", func(t *testing.T) {
		isolateGHAuth(t)
		var hit atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hit.Add(1)
			fmt.Fprint(w, `{"login":"me"}`)
		}))
		defer srv.Close()
		t.Setenv("GH_HOST", "github.com")
		t.Setenv("GH_TOKEN", "gh-token")
		t.Setenv("GITHUB_API_URL", srv.URL)
		if _, err := newGitHubCheckerSet(context.Background(), "github.com", true); err != nil {
			t.Fatal(err)
		}
		if hit.Load() == 0 {
			t.Error("the endpoint from clientConfig was not used")
		}
	})
}

func TestClientConfigActionsTenancyHost(t *testing.T) {
	isolateGHAuth(t)
	t.Setenv("GH_HOST", "tenant.ghe.com")
	t.Setenv("GITHUB_API_URL", "https://api.tenant.ghe.com")
	t.Setenv("GITHUB_GRAPHQL_URL", "https://api.tenant.ghe.com/graphql")
	t.Setenv("GITHUB_TOKEN", "ghs_actions")

	token, v3, v4, err := clientConfig("tenant.ghe.com", true)
	if err != nil {
		t.Fatal(err)
	}
	if token != "ghs_actions" || v3 != "https://api.tenant.ghe.com" || v4 != "https://api.tenant.ghe.com/graphql" {
		t.Errorf("got (%q, %q, %q)", token, v3, v4)
	}
}

func TestActionsHostDoesNotAliasGHESAPISubdomain(t *testing.T) {
	t.Setenv("GITHUB_API_URL", "https://api.ghes.example.com/api/v3")
	if actionsHost("ghes.example.com") {
		t.Error("api.ghes.example.com is a different GHES host from ghes.example.com")
	}
	t.Setenv("GITHUB_API_URL", "https://api.tenant.ghe.com")
	if !actionsHost("tenant.ghe.com") {
		t.Error("api.tenant.ghe.com is the API host of tenant.ghe.com")
	}
}

func newBackoffPool(newSet func(context.Context, string, bool) (checkerSet, error)) (*checkerPool, *fakeClock) {
	clock := &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	p := newCheckerPool(context.Background(), "github.com", newSet)
	p.now = clock.now
	return p, clock
}

func TestCheckerPoolBacksOffAfterFailure(t *testing.T) {
	errBuild := errors.New("boom")
	var count int
	failing := true
	p, clock := newBackoffPool(func(context.Context, string, bool) (checkerSet, error) {
		count++
		if failing {
			return nil, errBuild
		}
		return checkerSet{"pr": &stubChecker{}}, nil
	})
	if _, err := p.set("github.com"); !errors.Is(err, errBuild) || count != 1 {
		t.Fatalf("err = %v, count = %d", err, count)
	}
	for _, d := range []time.Duration{0, checkerBuildRetryInterval - 1} {
		clock.t = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(d)
		for range 5 {
			if _, err := p.set("github.com"); !errors.Is(err, errBuild) {
				t.Fatalf("err = %v, want it to wrap the original", err)
			}
		}
	}
	if count != 1 {
		t.Fatalf("count = %d, want 1 during backoff", count)
	}
	clock.advance(1)
	if _, err := p.set("github.com"); err == nil || count != 2 {
		t.Fatalf("err = %v, count = %d, want a retry", err, count)
	}
	failing = false
	clock.advance(checkerBuildRetryInterval)
	if _, err := p.set("github.com"); err != nil || count != 3 {
		t.Fatalf("err = %v, count = %d", err, count)
	}
	if _, err := p.set("github.com"); err != nil || count != 3 {
		t.Fatalf("err = %v, count = %d, want the cached set", err, count)
	}
}

func TestCheckerPoolRetriesWhenClockGoesBack(t *testing.T) {
	var count int
	p, clock := newBackoffPool(func(context.Context, string, bool) (checkerSet, error) {
		count++
		return nil, errors.New("boom")
	})
	_, _ = p.set("github.com")
	clock.advance(-time.Second)
	_, _ = p.set("github.com")
	if count != 2 {
		t.Errorf("count = %d, want 2", count)
	}
}

func TestCheckerPoolBackoffStartsAfterBuildEnds(t *testing.T) {
	var count int
	var clock *fakeClock
	p, c := newBackoffPool(func(context.Context, string, bool) (checkerSet, error) {
		count++
		clock.advance(50 * time.Second)
		return nil, errors.New("boom")
	})
	clock = c
	_, _ = p.set("github.com")
	clock.advance(checkerBuildRetryInterval - time.Second)
	_, _ = p.set("github.com")
	if count != 1 {
		t.Errorf("count = %d, want 1", count)
	}
}

func TestCheckerPoolConcurrentFailureBuildsOnce(t *testing.T) {
	var count atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	p, _ := newBackoffPool(func(context.Context, string, bool) (checkerSet, error) {
		if count.Add(1) == 1 {
			close(started)
		}
		<-release
		return nil, errors.New("boom")
	})
	var wg sync.WaitGroup
	var failed atomic.Int32
	for range 10 {
		wg.Go(func() {
			if _, err := p.set("github.com"); err != nil {
				failed.Add(1)
			}
		})
	}
	<-started
	close(release)
	wg.Wait()
	if count.Load() != 1 || failed.Load() != 10 {
		t.Errorf("count = %d, failed = %d, want 1 and 10", count.Load(), failed.Load())
	}
}

func TestCheckerPoolFailingHostDoesNotDelayOthers(t *testing.T) {
	p, _ := newBackoffPool(func(_ context.Context, host string, _ bool) (checkerSet, error) {
		if host == "broken.example.com" {
			return nil, errors.New("boom")
		}
		return checkerSet{"pr": &stubChecker{}}, nil
	})
	if _, err := p.set("broken.example.com"); err == nil {
		t.Fatal("expected an error")
	}
	if _, err := p.set("github.com"); err != nil {
		t.Fatalf("healthy host: %v", err)
	}
	if _, err := p.set("broken.example.com"); err == nil || !strings.Contains(err.Error(), "retrying after") {
		t.Errorf("broken host err = %v, want it within backoff", err)
	}
}

func TestBuildCheckerSetBaseURLWithoutTrailingSlash(t *testing.T) {
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		fmt.Fprint(w, `{"login":"me"}`)
	}))
	defer srv.Close()
	if _, err := buildCheckerSet(context.Background(), "ghe.example.com", staticTokenSource("secret"), srv.URL+"/api/v3", srv.URL+"/api/graphql"); err != nil {
		t.Fatal(err)
	}
	if path != "/api/v3/user" {
		t.Errorf("path = %q, want /api/v3/user", path)
	}
}

func TestCheckerPoolRecoversAtNextDefaultPoll(t *testing.T) {
	failing := true
	var clock *fakeClock
	p, c := newBackoffPool(func(context.Context, string, bool) (checkerSet, error) {
		clock.advance(200 * time.Millisecond)
		if failing {
			return nil, errors.New("boom")
		}
		return checkerSet{"pr": &stubChecker{}}, nil
	})
	clock = c
	_, _ = p.set("github.com")
	failing = false
	// The next tick of a default-interval rule is one interval after the
	// start of the failed build.
	clock.advance(rule.DefaultInterval - 200*time.Millisecond)
	if _, err := p.set("github.com"); err != nil {
		t.Fatalf("the poll one default interval later must rebuild: %v", err)
	}
}

func TestCheckerBackoffErrorCarriesWait(t *testing.T) {
	p, clock := newBackoffPool(func(context.Context, string, bool) (checkerSet, error) {
		return nil, errors.New("boom")
	})
	_, _ = p.set("github.com")
	clock.advance(10 * time.Second)
	_, err := p.set("github.com")
	var bo *errCheckerBackoff
	if !errors.As(err, &bo) || bo.wait != checkerBuildRetryInterval-10*time.Second {
		t.Fatalf("err = %v, want a backoff error with the remaining wait", err)
	}
}

func TestApiEndpointsTenancyAPIHost(t *testing.T) {
	v3, v4 := apiEndpoints("api.example.ghe.com")
	if v3 != "https://api.example.ghe.com" || v4 != "https://api.example.ghe.com/graphql" {
		t.Errorf("got %q %q", v3, v4)
	}
}
