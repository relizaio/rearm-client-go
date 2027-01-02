package rearm

import (
	"net/http"
	"net/url"
	"sync/atomic"
	"time"
)

// ExpireAccessToken makes a client's access token due now, as an hour passing would (tests only,
// for the external test package).
func ExpireAccessToken(c *Client) {
	c.transport.mu.Lock()
	defer c.transport.mu.Unlock()
	c.transport.bearerExp = time.Now().Add(-time.Second)
}

// SetRefreshWait shortens the deadline of a refresh made under the store's lock (tests only); the
// returned func restores it.
func SetRefreshWait(d time.Duration) (restore func()) {
	saved := refreshWait
	refreshWait = d
	return func() { refreshWait = saved }
}

// SetSecondTry shortens the wait before a second try and its random part (tests only); the returned
// func restores both.
func SetSecondTry(wait, jitter time.Duration) (restore func()) {
	savedWait, savedJitter := secondTryWait, secondTryJitter
	secondTryWait, secondTryJitter = wait, jitter
	return func() { secondTryWait, secondTryJitter = savedWait, savedJitter }
}

// SetLongTurn shortens the limit of the rule for calls that waited for their turn (tests only); the
// returned func restores it.
func SetLongTurn(d time.Duration) (restore func()) {
	saved := longTurn
	longTurn = d
	return func() { longTurn = saved }
}

// SetWallClock replaces the wall clock of the session refresh (tests only); the returned func
// restores it.
func SetWallClock(now func() time.Time) (restore func()) {
	saved := wallClock
	wallClock = now
	return func() { wallClock = saved }
}

// SetBearer gives a client an access token that is good until exp (tests only).
func SetBearer(c *Client, token string, exp time.Time) {
	c.transport.mu.Lock()
	defer c.transport.mu.Unlock()
	c.transport.bearer, c.transport.bearerExp = token, exp
}

// MayRepeat asks the rule for one request (tests only); download says that it belongs to a download.
func MayRepeat(req *http.Request, body []byte, download bool) bool {
	ctx := withCall(req.Context(), &callState{download: download, tries: new(atomic.Int64)})
	return mayRepeat(req.WithContext(ctx), body)
}

// WaitBeforeSecondTry is the wait after an answer with this Retry-After header (tests only).
func WaitBeforeSecondTry(retryAfter string, now time.Time) (time.Duration, bool) {
	return waitBeforeSecondTry(retryAfter, now)
}

// TransportOf is the transport of a client's requests (tests only).
func TransportOf(c *Client) http.RoundTripper { return c.transport }

// CheckOrigin asks the rule for redirects about one step (tests only).
func CheckOrigin(from, to *url.URL) error { return checkOrigin(from, to) }
