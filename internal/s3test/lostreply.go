package s3test

import (
	"io"
	"net"
	"net/http"
	"sync"
	"syscall"
)

// LoseReplies is an http.RoundTripper that sends every request on to the
// server, but throws away the server's reply to the first Lose requests that
// Match and returns a connection reset instead: the request landed, its reply
// never arrived. The AWS SDK's retryer then sends the request again, as it
// does when a real connection drops after the request was written.
type LoseReplies struct {
	Next  http.RoundTripper        // nil means http.DefaultTransport
	Match func(*http.Request) bool // which requests can lose their reply
	Lose  int                      // how many replies to lose

	mu      sync.Mutex
	lost    int
	matched int
}

// RoundTrip forwards r and loses its reply if it is one of the first Lose matches.
func (l *LoseReplies) RoundTrip(r *http.Request) (*http.Response, error) {
	next := l.Next
	if next == nil {
		next = http.DefaultTransport
	}

	lose := false

	if l.Match != nil && l.Match(r) {
		l.mu.Lock()
		l.matched++

		if l.lost < l.Lose {
			l.lost++
			lose = true
		}
		l.mu.Unlock()
	}

	resp, err := next.RoundTrip(r)
	if err != nil || !lose {
		return resp, err
	}

	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	return nil, &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}
}

// Lost is how many replies were lost so far.
func (l *LoseReplies) Lost() int {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.lost
}

// Matched is how many requests matched so far (lost or not), so a test can
// check that the SDK really sent a lost request again.
func (l *LoseReplies) Matched() int {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.matched
}

// IsCreate matches a create-only PUT (If-None-Match: *).
func IsCreate(r *http.Request) bool {
	return r.Method == http.MethodPut && r.Header.Get("If-None-Match") == "*"
}

// IsSwap matches a compare-and-swap PUT (If-Match: <etag>): a takeover or a renew.
func IsSwap(r *http.Request) bool {
	return r.Method == http.MethodPut && r.Header.Get("If-Match") != ""
}
