package server

import (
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
	resolve func() string
	ttl     time.Duration
	now     func() time.Time

	mu         sync.Mutex
	token      string
	resolvedAt time.Time
	rejected   bool
	// holdRejects is set when resolving after a rejection gave no newer
	// token. Rejections are then ignored until ttl passes, or every request
	// would start gh while the credentials stay broken.
	holdRejects bool
}

func newTokenSource(token string, resolve func() string) *tokenSource {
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

// Token returns the token to send. The lock is held while gh runs so that
// concurrent requests do not start several refreshes, each of which rotates
// the refresh token.
func (s *tokenSource) Token() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if s.rejected || now.Sub(s.resolvedAt) >= s.ttl || now.Before(s.resolvedAt) {
		// Keep the previous token when gh returns nothing, for example while
		// gh is briefly unavailable. The next resolve is then due after ttl.
		prev := s.token
		if t := s.resolve(); t != "" {
			s.token = t
		}
		s.holdRejects = s.rejected && s.token == prev
		s.resolvedAt = now
		s.rejected = false
	}
	return s.token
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
	token := t.src.Token()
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
