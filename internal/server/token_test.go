package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/k1LoW/gh-wait/internal/rule"
)

func staticTokenSource(token string) *tokenSource {
	return newTokenSource(token, func() string { return token })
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
	s := newTokenSource(initial, func() string {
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
	if got := s.Token(); got != "t1" {
		t.Errorf("Token() = %q, want t1", got)
	}
	if *calls != 0 {
		t.Errorf("resolve calls = %d, want 0", *calls)
	}
}

func TestTokenSourceResolvesAfterTTL(t *testing.T) {
	s, clock, calls := newTestTokenSource("t1", "t2", "t3")
	clock.advance(tokenTTL)
	if got := s.Token(); got != "t2" {
		t.Errorf("Token() = %q, want t2", got)
	}
	if got := s.Token(); got != "t2" {
		t.Errorf("Token() right after resolving = %q, want t2", got)
	}
	if *calls != 1 {
		t.Errorf("resolve calls = %d, want 1", *calls)
	}
}

func TestTokenSourceResolvesWhenClockGoesBack(t *testing.T) {
	s, clock, _ := newTestTokenSource("t1", "t2")
	clock.advance(-time.Hour)
	if got := s.Token(); got != "t2" {
		t.Errorf("Token() = %q, want t2", got)
	}
}

func TestTokenSourceKeepsTokenWhenResolveFails(t *testing.T) {
	s, clock, calls := newTestTokenSource("t1")
	clock.advance(tokenTTL)
	if got := s.Token(); got != "t1" {
		t.Errorf("Token() = %q, want t1", got)
	}
	if got := s.Token(); got != "t1" {
		t.Errorf("Token() = %q, want t1", got)
	}
	if *calls != 1 {
		t.Errorf("resolve calls = %d, want 1 (a failed resolve must not be retried on every request)", *calls)
	}
}

func TestTokenSourceResolvesAfterReject(t *testing.T) {
	s, _, _ := newTestTokenSource("t1", "t2")
	s.reject("t1")
	if got := s.Token(); got != "t2" {
		t.Errorf("Token() = %q, want t2", got)
	}
}

func TestTokenSourceIgnoresRejectOfReplacedToken(t *testing.T) {
	s, clock, calls := newTestTokenSource("t1", "t2", "t3")
	clock.advance(tokenTTL)
	if got := s.Token(); got != "t2" {
		t.Fatalf("Token() = %q, want t2", got)
	}
	// A request sent with t1 before the resolve comes back rejected.
	s.reject("t1")
	if got := s.Token(); got != "t2" {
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
