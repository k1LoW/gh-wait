package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cli/go-gh/v2/pkg/config"
	"github.com/k1LoW/gh-wait/internal/rule"
)

func staticTokenSource(token string) *tokenSource {
	return newTokenSource(token, func(string) string { return token })
}

func tokenOf(t *testing.T, s *tokenSource) string {
	t.Helper()
	token, err := s.Token(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return token
}

// fakeClock is a settable clock for tokenSource.
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time          { return c.t }
func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }

// newTestTokenSource returns a source whose resolve returns the tokens in
// order, repeating the last one, and counts the calls.
func newTestTokenSource(initial string, resolved ...string) (*tokenSource, *fakeClock, *int) {
	clock := &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	calls := 0
	s := newTokenSource(initial, func(string) string {
		calls++
		if len(resolved) == 0 {
			return ""
		}
		t := resolved[0]
		if len(resolved) > 1 {
			resolved = resolved[1:]
		}
		return t
	})
	s.now = clock.now
	s.resolvedAt = clock.now()
	return s, clock, &calls
}

func TestTokenSourceReusesTokenWithinTTL(t *testing.T) {
	s, clock, calls := newTestTokenSource("t1", "t2")
	clock.advance(tokenTTL - time.Second)
	if got := tokenOf(t, s); got != "t1" {
		t.Errorf("Token() = %q, want t1", got)
	}
	if *calls != 0 {
		t.Errorf("resolve calls = %d, want 0", *calls)
	}
}

func TestTokenSourceResolvesAfterTTL(t *testing.T) {
	s, clock, calls := newTestTokenSource("t1", "t2", "t3")
	clock.advance(tokenTTL)
	if got := tokenOf(t, s); got != "t2" {
		t.Errorf("Token() = %q, want t2", got)
	}
	if got := tokenOf(t, s); got != "t2" {
		t.Errorf("Token() right after resolving = %q, want t2", got)
	}
	if *calls != 1 {
		t.Errorf("resolve calls = %d, want 1", *calls)
	}
}

func TestTokenSourceResolvesWhenClockGoesBack(t *testing.T) {
	s, clock, _ := newTestTokenSource("t1", "t2")
	clock.advance(-time.Hour)
	if got := tokenOf(t, s); got != "t2" {
		t.Errorf("Token() = %q, want t2", got)
	}
}

func TestTokenSourceKeepsTokenWhenResolveFails(t *testing.T) {
	s, clock, calls := newTestTokenSource("t1")
	clock.advance(tokenTTL)
	if got := tokenOf(t, s); got != "t1" {
		t.Errorf("Token() = %q, want t1", got)
	}
	if got := tokenOf(t, s); got != "t1" {
		t.Errorf("Token() = %q, want t1", got)
	}
	if *calls != 1 {
		t.Errorf("resolve calls = %d, want 1 (a failed resolve must not be retried on every request)", *calls)
	}
}

func TestTokenSourceResolvesAfterReject(t *testing.T) {
	s, _, _ := newTestTokenSource("t1", "t2")
	s.reject("t1")
	if got := tokenOf(t, s); got != "t2" {
		t.Errorf("Token() = %q, want t2", got)
	}
}

func TestTokenSourceIgnoresRejectOfReplacedToken(t *testing.T) {
	s, clock, calls := newTestTokenSource("t1", "t2", "t3")
	clock.advance(tokenTTL)
	if got := tokenOf(t, s); got != "t2" {
		t.Fatalf("Token() = %q, want t2", got)
	}
	// A request sent with t1 before the resolve comes back rejected.
	s.reject("t1")
	if got := tokenOf(t, s); got != "t2" {
		t.Errorf("Token() = %q, want t2", got)
	}
	if *calls != 1 {
		t.Errorf("resolve calls = %d, want 1", *calls)
	}
}

func TestTokenHTTPClientSendsCurrentToken(t *testing.T) {
	var mu sync.Mutex
	var got []string
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.Header.Get("Authorization"))
		st := status
		mu.Unlock()
		w.WriteHeader(st)
	}))
	defer srv.Close()

	s, clock, _ := newTestTokenSource("t1", "t2", "t3")
	hc := newTokenHTTPClient(s)
	get := func() {
		t.Helper()
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}

	get()
	clock.advance(tokenTTL)
	mu.Lock()
	status = http.StatusUnauthorized
	mu.Unlock()
	get()
	mu.Lock()
	status = http.StatusOK
	mu.Unlock()
	get()

	want := []string{"token t1", "token t2", "token t3"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("Authorization headers = %v, want %v", got, want)
	}
}

func TestTokenSourceHoldsRejectsWhenNoNewerToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	s, clock, calls := newTestTokenSource("t1", "t1")
	hc := newTokenHTTPClient(s)
	get := func() {
		t.Helper()
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}

	for range 5 {
		get()
	}
	if *calls != 1 {
		t.Errorf("resolve calls = %d, want 1", *calls)
	}
	clock.advance(tokenTTL)
	get()
	get()
	if *calls != 3 {
		t.Errorf("resolve calls after ttl = %d, want 3 (once for ttl, once for the next rejection)", *calls)
	}
}

func TestNewGitHubCheckerSetResolvesTokenAgain(t *testing.T) {
	isolateGHAuth(t)
	var mu sync.Mutex
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		mu.Lock()
		got = append(got, auth)
		mu.Unlock()
		switch {
		case auth == "token old" && r.URL.Path != "/user":
			w.WriteHeader(http.StatusUnauthorized)
		case r.URL.Path == "/user":
			fmt.Fprint(w, `{"login":"me"}`)
		default:
			fmt.Fprint(w, `{"state":"open"}`)
		}
	}))
	defer srv.Close()
	t.Setenv("GH_HOST", "github.com")
	t.Setenv("GH_TOKEN", "old")
	t.Setenv("GITHUB_API_URL", srv.URL)

	set, err := newGitHubCheckerSet(context.Background(), "github.com", true)
	if err != nil {
		t.Fatal(err)
	}
	// gh rotated the token after the set was built.
	t.Setenv("GH_TOKEN", "new")
	r := &rule.WatchRule{Type: "issue", Repo: "o/r", Number: 1, Conditions: []string{"closed"}}
	if _, _, err := set["issue"].Check(context.Background(), r); err == nil {
		t.Fatal("the request with the rotated-out token should fail")
	}
	if _, _, err := set["issue"].Check(context.Background(), r); err != nil {
		t.Fatalf("the next check should use the new token: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if last := got[len(got)-1]; last != "token new" {
		t.Errorf("Authorization headers = %v, want the last one to be %q", got, "token new")
	}
}

func TestTokenSourceHonorsContextWhileResolving(t *testing.T) {
	release := make(chan struct{})
	var calls atomic.Int32
	s := newTokenSource("t1", func(string) string {
		calls.Add(1)
		<-release
		return "t2"
	})
	s.reject("t1")

	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			start := time.Now()
			if _, err := s.Token(ctx); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("err = %v, want context.DeadlineExceeded", err)
			}
			if d := time.Since(start); d > time.Second {
				t.Errorf("Token returned after %v, want it to stop at the context deadline", d)
			}
		})
	}
	wg.Wait()

	close(release)
	if got := tokenOf(t, s); got != "t2" {
		t.Errorf("Token() after gh finished = %q, want t2", got)
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("resolve calls = %d, want 1 (concurrent callers share one gh run)", n)
	}
}

func TestBuildCheckerSetPinsAuthenticatedUser(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"login":"alice"}`)
	}))
	defer srv.Close()

	var mu sync.Mutex
	var users []string
	src := newTokenSource("t1", func(user string) string {
		mu.Lock()
		defer mu.Unlock()
		users = append(users, user)
		return "t2"
	})
	if _, err := buildCheckerSet(context.Background(), "ghe.example.com", src, srv.URL+"/", srv.URL+"/graphql"); err != nil {
		t.Fatal(err)
	}
	src.reject("t1")
	_ = tokenOf(t, src)

	mu.Lock()
	defer mu.Unlock()
	if fmt.Sprint(users) != "[alice]" {
		t.Errorf("resolved for %v, want [alice], the login the checkers filter as self", users)
	}
}

// fakeGHEnv makes the test binary act as gh. A shell script would do, but
// Windows cannot execute one.
const fakeGHEnv = "GH_WAIT_TEST_FAKE_GH"

func TestMain(m *testing.M) {
	if os.Getenv(fakeGHEnv) == "1" {
		os.Exit(fakeGH(os.Args[1:]))
	}
	os.Exit(m.Run())
}

// fakeGHDirEnv points the fake gh at a directory of answers that tests can
// rewrite between runs: "active" without --user and "user-<name>" with it.
const fakeGHDirEnv = "GH_WAIT_TEST_FAKE_GH_DIR"

// fakeGH answers `gh auth token` for an active account and for alice, and
// fails for any other --user, as gh does for an account it is not logged in
// to. It fails for --secure-storage, which models a login kept in hosts.yml
// with nothing in the keyring.
func fakeGH(args []string) int {
	// Log before anything can fail, so that --secure-storage runs are counted.
	if dir := os.Getenv(fakeGHDirEnv); dir != "" {
		if f, err := os.OpenFile(filepath.Join(dir, "calls"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil { //nolint:gosec
			fmt.Fprintln(f, strings.Join(args, " "))
			_ = f.Close()
		}
	}
	user := ""
	for i, a := range args {
		if a == "--secure-storage" {
			return 1
		}
		if a == "--user" && i+1 < len(args) {
			user = args[i+1]
		}
	}
	if dir := os.Getenv(fakeGHDirEnv); dir != "" {
		name := "active"
		if user != "" {
			name = "user-" + user
		}
		b, err := os.ReadFile(filepath.Join(dir, name)) //nolint:gosec
		if err != nil {
			return 1
		}
		fmt.Println(strings.TrimSpace(string(b)))
		return 0
	}
	if user != "" {
		if user != "alice" {
			return 1
		}
		fmt.Println("tok-alice")
		return 0
	}
	fmt.Println("tok-active")
	return 0
}

// useFakeGH makes resolveToken run the fake gh, answering from the returned
// directory.
func useFakeGH(t *testing.T) string {
	t.Helper()
	isolateGHAuth(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	t.Setenv("GH_PATH", exe)
	t.Setenv(fakeGHEnv, "1")
	t.Setenv(fakeGHDirEnv, dir)
	return dir
}

func setFakeGHToken(t *testing.T, dir, name, token string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// stubGHConfig replaces go-gh's config, which config.Read loads only once per
// process, to model the stale cache of a long-running server.
func stubGHConfig(t *testing.T, hostsYAML string) {
	t.Helper()
	orig := config.Read
	config.Read = func(*config.Config) (*config.Config, error) {
		return config.ReadFromString(hostsYAML), nil
	}
	t.Cleanup(func() { config.Read = orig })
}

const staleHostsYAML = "hosts:\n  ghe.example.com:\n    oauth_token: tok-stale\n    user: bob\n"

func TestResolveTokenPrefersGHOverCachedConfig(t *testing.T) {
	stubGHConfig(t, staleHostsYAML)
	dir := useFakeGH(t)
	setFakeGHToken(t, dir, "active", "tok-new")
	setFakeGHToken(t, dir, "user-alice", "tok-alice-new")

	if got := resolveToken("ghe.example.com", ""); got != "tok-new" {
		t.Errorf("resolveToken(\"\") = %q, want tok-new", got)
	}
	if got := resolveToken("ghe.example.com", "alice"); got != "tok-alice-new" {
		t.Errorf("resolveToken(alice) = %q, want tok-alice-new", got)
	}
}

func TestResolveTokenPinnedUserIgnoresActiveAccountToken(t *testing.T) {
	stubGHConfig(t, staleHostsYAML)
	dir := useFakeGH(t)

	if got := resolveToken("ghe.example.com", "carol"); got != "" {
		t.Errorf("resolveToken(carol) = %q, want \"\" rather than the active account's token", got)
	}
	setFakeGHToken(t, dir, "user-alice", "tok-alice")
	if got := resolveToken("ghe.example.com", "alice"); got != "tok-alice" {
		t.Errorf("resolveToken(alice) = %q, want tok-alice", got)
	}
}

func TestResolveTokenFallsBackToConfigWithoutGH(t *testing.T) {
	stubGHConfig(t, "hosts:\n  ghe.example.com:\n    oauth_token: tok-config\n    user: bob\n")
	isolateGHAuth(t)

	if got := resolveToken("ghe.example.com", ""); got != "tok-config" {
		t.Errorf("resolveToken(\"\") = %q, want tok-config", got)
	}
	if got := resolveToken("ghe.example.com", "alice"); got != "" {
		t.Errorf("resolveToken(alice) = %q, want \"\"", got)
	}
}

func writeHostsYML(t *testing.T, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(os.Getenv("GH_CONFIG_DIR"), "hosts.yml"), []byte(body), 0o600); err != nil { //nolint:gosec
		t.Fatal(err)
	}
}

func TestResolveTokenPinnedActiveUserPrefersHostsYML(t *testing.T) {
	stubGHConfig(t, staleHostsYAML)
	dir := useFakeGH(t)
	writeHostsYML(t, "ghe.example.com:\n    oauth_token: tok-new\n    user: alice\n")
	// A leftover keyring entry answers --user, as gh reads the keyring first.
	setFakeGHToken(t, dir, "user-alice", "tok-keyring-stale")
	setFakeGHToken(t, dir, "active", "tok-new")

	if got := resolveToken("ghe.example.com", "alice"); got != "tok-new" {
		t.Errorf("resolveToken(alice) = %q, want tok-new", got)
	}
	// Another account is pinned: the active account's token must not be used.
	if got := resolveToken("ghe.example.com", "carol"); got != "" {
		t.Errorf("resolveToken(carol) = %q, want \"\"", got)
	}
}

func TestResolveTokenPinnedActiveUserWithoutUsersMap(t *testing.T) {
	stubGHConfig(t, staleHostsYAML)
	dir := useFakeGH(t)
	writeHostsYML(t, "ghe.example.com:\n    oauth_token: tok-new\n    user: alice\n")
	// gh has no users.alice entry, so --user fails.
	setFakeGHToken(t, dir, "active", "tok-new")

	if got := resolveToken("ghe.example.com", "alice"); got != "tok-new" {
		t.Errorf("resolveToken(alice) = %q, want tok-new", got)
	}
}

func TestResolveTokenPinnedActiveUserWithoutGH(t *testing.T) {
	stubGHConfig(t, staleHostsYAML)
	isolateGHAuth(t)
	writeHostsYML(t, "ghe.example.com:\n    oauth_token: tok-file\n    user: alice\n")

	if got := resolveToken("ghe.example.com", "alice"); got != "tok-file" {
		t.Errorf("resolveToken(alice) = %q, want tok-file", got)
	}
	if got := resolveToken("ghe.example.com", "carol"); got != "" {
		t.Errorf("resolveToken(carol) = %q, want \"\"", got)
	}
}

func TestResolveTokenEnvWinsWithoutRunningGH(t *testing.T) {
	tests := []struct {
		host, env string
	}{
		{"ghe.example.com", "GH_ENTERPRISE_TOKEN"},
		{"github.com", "GH_TOKEN"},
	}
	for _, tt := range tests {
		t.Run(tt.host, func(t *testing.T) {
			dir := useFakeGH(t)
			setFakeGHToken(t, dir, "active", "tok-gh")
			setFakeGHToken(t, dir, "user-alice", "tok-gh")
			t.Setenv(tt.env, "tok-env")

			if got := resolveToken(tt.host, "alice"); got != "tok-env" {
				t.Errorf("resolveToken(alice) = %q, want tok-env", got)
			}
			if _, err := os.Stat(filepath.Join(dir, "calls")); !os.IsNotExist(err) {
				t.Errorf("gh was run although the environment has a token (stat err = %v)", err)
			}
		})
	}
}

func TestNewGitHubCheckerSetRecoversFromRotatedHostsToken(t *testing.T) {
	const host = "ghe.example.com"
	stubGHConfig(t, "hosts:\n  "+host+":\n    oauth_token: old\n    user: alice\n")
	dir := useFakeGH(t)
	setFakeGHToken(t, dir, "active", "old")
	setFakeGHToken(t, dir, "user-alice", "old")

	var mu sync.Mutex
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		mu.Lock()
		got = append(got, auth)
		mu.Unlock()
		switch {
		case r.URL.Path == "/user":
			fmt.Fprint(w, `{"login":"alice"}`)
		case auth == "token old":
			w.WriteHeader(http.StatusUnauthorized)
		default:
			fmt.Fprint(w, `{"state":"open"}`)
		}
	}))
	defer srv.Close()

	src := newTokenSource(resolveToken(host, ""), func(user string) string {
		return resolveToken(host, user)
	})
	set, err := buildCheckerSet(context.Background(), host, src, srv.URL+"/", srv.URL+"/graphql")
	if err != nil {
		t.Fatal(err)
	}
	// gh auth login replaced the token, while the cached config still says old.
	setFakeGHToken(t, dir, "user-alice", "new")

	r := &rule.WatchRule{Type: "issue", Repo: "o/r", Number: 1, Conditions: []string{"closed"}}
	if _, _, err := set["issue"].Check(context.Background(), r); err == nil {
		t.Fatal("the request with the rotated-out token should fail")
	}
	if _, _, err := set["issue"].Check(context.Background(), r); err != nil {
		t.Fatalf("the next check should use the new token: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if last := got[len(got)-1]; last != "token new" {
		t.Errorf("Authorization headers = %v, want the last one to be %q", got, "token new")
	}
}

func TestResolveTokenForUser(t *testing.T) {
	isolateGHAuth(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(fakeGHEnv, "1")
	t.Setenv("GH_PATH", exe)

	if got := resolveToken("ghe.example.com", "alice"); got != "tok-alice" {
		t.Errorf("resolveToken(alice) = %q, want tok-alice", got)
	}
	if got := resolveToken("ghe.example.com", ""); got != "tok-active" {
		t.Errorf("resolveToken(\"\") = %q, want tok-active", got)
	}
	if got := resolveToken("ghe.example.com", "bob"); got != "" {
		t.Errorf("resolveToken(bob) = %q, want \"\" rather than the active account's token", got)
	}
}

func ghCalls(t *testing.T, dir string) int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "calls"))
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return len(strings.Split(strings.TrimSpace(string(b)), "\n"))
}

func TestNewGitHubCheckerSetRunsGHOnceForDefaultHost(t *testing.T) {
	srv, _ := userServer(t)
	stubGHConfig(t, "hosts: {}\n")
	dir := useFakeGH(t)
	t.Setenv("GH_HOST", "github.com")
	t.Setenv("GITHUB_API_URL", srv.URL)
	t.Setenv("GITHUB_GRAPHQL_URL", srv.URL+"/graphql")
	setFakeGHToken(t, dir, "active", "tok")
	if _, err := newGitHubCheckerSet(context.Background(), "github.com", true); err != nil {
		t.Fatal(err)
	}
	if n := ghCalls(t, dir); n != 1 {
		t.Errorf("gh started %d times, want 1", n)
	}
}

func TestBuildCheckerSetDoesNotRunGH(t *testing.T) {
	srv, _ := userServer(t)
	stubGHConfig(t, "hosts: {}\n")
	dir := useFakeGH(t)
	t.Setenv("GH_HOST", "github.com")
	if _, err := buildCheckerSet(context.Background(), "ghe.example.com", staticTokenSource("secret"), srv.URL+"/", srv.URL+"/graphql"); err != nil {
		t.Fatal(err)
	}
	if n := ghCalls(t, dir); n != 0 {
		t.Errorf("gh started %d times, want 0", n)
	}
}

func TestCheckerPoolStartsGHOncePerRetryIntervalWhileUserIs401(t *testing.T) {
	srv, _ := userServer(t, 401, 401, 401, 401, 401, 401, 401, 401, 401, 401)
	stubGHConfig(t, "hosts: {}\n")
	dir := useFakeGH(t)
	t.Setenv("GH_HOST", "github.com")
	t.Setenv("GITHUB_API_URL", srv.URL)
	setFakeGHToken(t, dir, "active", "tok")
	clock := &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	pool := newCheckerPool(context.Background(), "github.com", newGitHubCheckerSet)
	pool.now = clock.now
	round := func() {
		for range 5 {
			for range 3 {
				if _, err := pool.checkerFor(&rule.WatchRule{Type: "pr", Host: "github.com"}); err == nil {
					t.Fatal("expected an error")
				}
			}
		}
	}
	round()
	if n := ghCalls(t, dir); n != 1 {
		t.Errorf("gh started %d times, want 1", n)
	}
	clock.advance(checkerBuildRetryInterval)
	round()
	if n := ghCalls(t, dir); n != 2 {
		t.Errorf("gh started %d times, want 2", n)
	}
}

func TestNewGitHubCheckerSetNoTokenRunsGHOnce(t *testing.T) {
	stubGHConfig(t, "hosts: {}\n")
	dir := useFakeGH(t)
	t.Setenv("GH_HOST", "github.com")
	t.Setenv("GITHUB_APP_ID", "")
	t.Setenv("GITHUB_APP_PRIVATE_KEY", "")
	if _, err := newGitHubCheckerSet(context.Background(), "github.com", true); err == nil {
		t.Fatal("expected an error")
	}
	if n := ghCalls(t, dir); n != 1 {
		t.Errorf("gh started %d times, want 1", n)
	}
}
