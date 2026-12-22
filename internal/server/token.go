package server

import (
	"context"
	"net"
	"net/http"
	"sync"
	"time"
)

// tokenTTL is how long a resolved token is reused before asking gh again.
// gh refreshes an expiring token 10 minutes before it expires, so a token
// reused for less than that is still valid. Asking gh on every request
// instead would start a gh process for each API call.
const tokenTTL = 5 * time.Minute

// tokenSource holds the token for one host and resolves it again once it is
// older than ttl or a request with it was rejected. The server outlives an
// expiring token (about 8 hours), and gh may rotate the token at any time.
type tokenSource struct {
	// resolve returns the token gh has for user, or for gh's active account
	// when user is empty. It returns "" when gh has none.
	resolve func(user string) string
	ttl     time.Duration
	now     func() time.Time

	mu         sync.Mutex
	token      string
	user       string
	resolvedAt time.Time
	rejected   bool
	// holdRejects is set when resolving after a rejection gave no newer
	// token. Rejections are then ignored until ttl passes, or every request
	// would start gh while the credentials stay broken.
	holdRejects bool
	// resolving is closed when the running resolve finishes. It is nil when
	// no resolve is running.
	resolving chan struct{}
}

func newTokenSource(token string, resolve func(user string) string) *tokenSource {
	s := &tokenSource{
		resolve: resolve,
		ttl:     tokenTTL,
		// Use the wall clock rather than the monotonic clock. On macOS the
		// monotonic clock stops while the machine sleeps, so a token cached
		// before a night of sleep would look fresh after waking.
		now:   func() time.Time { return time.Now().Round(0) },
		token: token,
	}
	s.resolvedAt = s.now()
	return s
}

// pin makes later resolves return the token of user, so that the server
// keeps acting as the account whose login the checkers filter as self, even
// after `gh auth switch` changes gh's active account.
func (s *tokenSource) pin(user string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.user = user
}

func (s *tokenSource) due() bool {
	now := s.now()
	return s.rejected || now.Sub(s.resolvedAt) >= s.ttl || now.Before(s.resolvedAt)
}

// Token returns the token to send. When a resolve is due it waits for gh
// until ctx is done. gh runs outside the lock and is not stopped when ctx is
// done, because gh may be refreshing, and a refresh stopped halfway can lose
// the credential. Concurrent callers share one resolve, so gh does not start
// several refreshes, each of which rotates the refresh token.
func (s *tokenSource) Token(ctx context.Context) (string, error) {
	s.mu.Lock()
	if !s.due() {
		defer s.mu.Unlock()
		return s.token, nil
	}
	done := s.resolving
	if done == nil {
		done = make(chan struct{})
		s.resolving = done
		go s.runResolve(done, s.user, s.token, s.rejected)
	}
	s.mu.Unlock()

	select {
	case <-done:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.token, nil
}

func (s *tokenSource) runResolve(done chan struct{}, user, prev string, rejected bool) {
	t := s.resolve(user)
	s.mu.Lock()
	// Keep the previous token when gh returns nothing, for example while
	// gh is briefly unavailable. The next resolve is then due after ttl.
	if t != "" {
		s.token = t
	}
	s.holdRejects = rejected && s.token == prev
	s.resolvedAt = s.now()
	s.rejected = false
	s.resolving = nil
	s.mu.Unlock()
	close(done)
}

// reject marks token as no longer accepted, unless it was already replaced.
func (s *tokenSource) reject(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token == token && !s.holdRejects {
		s.rejected = true
	}
}

// tokenTransport sets the current token of src on every request.
type tokenTransport struct {
	base http.RoundTripper
	src  *tokenSource
}

func (t *tokenTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	token, err := t.src.Token(r.Context())
	if err != nil {
		return nil, err
	}
	req := r.Clone(r.Context())
	req.Header.Set("Authorization", "token "+token)
	resp, err := t.base.RoundTrip(req)
	if err == nil && resp.StatusCode == http.StatusUnauthorized {
		// The request is not retried here. The next poll resolves the token
		// again, and a retry would need to replay GraphQL request bodies.
		t.src.reject(token)
	}
	return resp, err
}

// newTokenHTTPClient returns an HTTP client that authenticates with src. It
// uses the same timeouts go-github-client uses for its own client, which it
// does not apply to a client passed to it.
func newTokenHTTPClient(src *tokenSource) *http.Client {
	return &http.Client{
		Timeout: 30 * time.Second,
		Transport: &tokenTransport{
			base: &http.Transport{
				DialContext:         (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
				TLSHandshakeTimeout: 5 * time.Second,
			},
			src: src,
		},
	}
}
