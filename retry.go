package rearm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Khan/genqlient/graphql"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/parser"
)

// One second try. A brief server fault (500, 502, 503 or 504) gets one more try after a short wait
// when the request can safely be sent twice. A call has one such try, whatever it has to send, and
// a mutation or an upload is never sent again after a 5xx, because the status does not show that it
// did not run.

// The times of a second try (variables so tests can shorten them).
var (
	// secondTryWait is the shortest wait, and secondTryJitter the random part that is added to it.
	secondTryWait   = time.Second
	secondTryJitter = time.Second
	// retryAfterCap is the longest Retry-After that is waited for; a longer one means no second try.
	retryAfterCap = 5 * time.Second
	// longTurn is how long a call may wait for its turn to renew the token and still have a second
	// try for its own token request.
	longTurn = time.Second
)

// What the error of a call says about its second try, after the status. The words are constant, so
// the same failure always reads the same.
const (
	noteTriedTwice = " (tried twice)"
	noteLongerWait = " (not retried: the server asked for a longer wait)"
	noteNotAgain   = " (not sent again after a server fault)"
)

// WithoutRetry switches the second try after a brief server fault off, for a caller that repeats
// failed calls itself.
func WithoutRetry() Option { return func(o *options) { o.noRetry = true } }

// callState is what one call may still spend, and what its error says about it. A call is one
// operation: a typed function, a Raw, an UploadMultipart or a DownloadArtifact. It runs in one
// goroutine, so there is no lock.
type callState struct {
	asked    time.Time // when the call got in line for a renewal
	spent    bool      // no second try any more
	download bool      // the call is an artifact download, the only one that begins with a GET
	note     string    // "" or one of the notes above, about the request answered last

	tries *atomic.Int64 // the second tries of the call's client, of all its calls
	began int64         // how many of them were over when this call began
}

type callKey struct{}

// callOf is the state of the call ctx belongs to; nil means nothing is tried twice.
func callOf(ctx context.Context) *callState {
	if ctx == nil {
		return nil
	}
	st, _ := ctx.Value(callKey{}).(*callState)
	return st
}

// noteOf is what the error of the call says after a status.
func noteOf(ctx context.Context) string {
	if st := callOf(ctx); st != nil {
		return st.note
	}
	return ""
}

// withCall begins a call. A nil context stays nil: net/http refuses it with its own error.
func withCall(ctx context.Context, st *callState) context.Context {
	if ctx == nil {
		return nil
	}
	st.began = st.tries.Load()
	return context.WithValue(ctx, callKey{}, st)
}

// beginCall begins a call of the client, unless it was built WithoutRetry.
func (c *Client) beginCall(ctx context.Context, download bool) context.Context {
	if c.transport == nil {
		return ctx
	}
	return c.transport.beginCall(ctx, download)
}

func (t *authTransport) beginCall(ctx context.Context, download bool) context.Context {
	if t.noRetry {
		return ctx
	}
	return withCall(ctx, &callState{download: download, tries: &t.tries})
}

// callClient is the graphql.Client behind the typed functions: each request is a call of its own.
type callClient struct {
	next      graphql.Client
	transport *authTransport
}

func (c callClient) MakeRequest(ctx context.Context, req *graphql.Request, resp *graphql.Response) error {
	if ctx == nil {
		ctx = context.Background() // genqlient accepts a nil context
	}
	ctx = c.transport.beginCall(ctx, false)
	err := refusalOnly(c.next.MakeRequest(ctx, req, resp))
	// the error of a token request has its note inside already
	var he *graphql.HTTPError
	if note := noteOf(ctx); note != "" && errors.As(err, &he) {
		return fmt.Errorf("%w%s", err, note)
	}
	return err
}

// briefFault says whether a status can stand for a fault that is over in a moment.
func briefFault(status int) bool {
	switch status {
	case http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// statusFailure says whether a token endpoint's answer is a failure of the server whatever its body
// says. A fault and a rate limit are no verdict on the credential.
func statusFailure(status int) bool {
	return status >= http.StatusInternalServerError || status == http.StatusTooManyRequests
}

// tryTwice sends once, and once more after a brief server fault when the call's budget and may allow
// it. may is asked when the answer comes, and again right before the second send.
func tryTwice(ctx context.Context, may func(status int) bool, send func() (*http.Response, error)) (*http.Response, error) {
	st := callOf(ctx)
	if st == nil {
		return send()
	}
	st.note = ""
	resp, err := send()
	if err != nil || !briefFault(resp.StatusCode) || st.spent || !may(resp.StatusCode) {
		return resp, err
	}
	now := time.Now()
	wait, ok := waitBeforeSecondTry(resp.Header.Get("Retry-After"), now)
	if !ok {
		st.note = noteLongerWait
		return resp, nil
	}
	if deadline, ok := ctx.Deadline(); ok && deadline.Before(now.Add(wait)) {
		return resp, nil
	}
	// Counted when it is over, not when it begins: a mutation that begins during the wait has to see
	// the count move. A second try that fails or is given up counts too (see refusedForGood).
	defer st.tries.Add(1)
	status := resp.StatusCode
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
	}
	if err := ctx.Err(); err != nil {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("rearm: waiting for a second try after status %d: %w", status, err)
	}
	if !may(status) {
		return resp, nil // still unread: the caller reads and closes it
	}
	st.spent = true
	// Closed without reading it, on purpose: a body that stalls would hold the second try back without
	// a limit. On HTTP/1 this costs the connection, and the second try opens a new one.
	_ = resp.Body.Close()
	resp, err = send()
	if err != nil {
		return nil, fmt.Errorf("rearm: second try after status %d: %w", status, err)
	}
	st.note = noteTriedTwice
	return resp, nil
}

// waitBeforeSecondTry is the wait after an answer with this Retry-After header; false means that the
// server asked for more than the client waits.
func waitBeforeSecondTry(retryAfter string, now time.Time) (time.Duration, bool) {
	asked, ok := parseRetryAfter(strings.TrimSpace(retryAfter), now)
	if !ok {
		return 0, false
	}
	wait := max(secondTryWait, asked)
	if secondTryJitter > 0 { // rand.N panics on 0
		wait += rand.N(secondTryJitter)
	}
	return wait, true
}

// parseRetryAfter reads whole seconds or an HTTP date. A value that is missing, not readable or not
// ahead is 0; false means more than retryAfterCap.
func parseRetryAfter(v string, now time.Time) (time.Duration, bool) {
	seconds, err := strconv.ParseInt(v, 10, 64)
	switch {
	case err == nil || errors.Is(err, strconv.ErrRange): // out of range is the largest or the smallest number
		// compared before it is multiplied, which could overflow
		if seconds > int64(retryAfterCap/time.Second) {
			return 0, false
		}
		return time.Duration(max(seconds, 0)) * time.Second, true
	default:
		at, err := http.ParseTime(v)
		if err != nil {
			return 0, true
		}
		ahead := at.Sub(now)
		return max(ahead, 0), ahead <= retryAfterCap
	}
}

// mayRepeat says whether a request can safely be sent twice: the GET of an artifact download, or a
// JSON document that holds nothing but queries. The document itself decides, never a name; what the
// client cannot tell is not repeated. (A GET of another call is what net/http makes of a redirected
// POST. To repeat it would do no harm, but a mutation's error would then say that it was tried twice.)
func mayRepeat(req *http.Request, body []byte) bool {
	if req.Method == http.MethodGet && len(body) == 0 {
		st := callOf(req.Context())
		return st != nil && st.download
	}
	if req.Method != http.MethodPost {
		return false
	}
	if mt, _, err := mime.ParseMediaType(req.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		return false
	}
	// a map, because a struct would also take a member whose name differs in case
	var members map[string]json.RawMessage
	var query string
	if json.Unmarshal(body, &members) != nil || json.Unmarshal(members["query"], &query) != nil {
		return false
	}
	doc, err := parser.ParseQuery(&ast.Source{Name: "request", Input: query})
	if err != nil || len(doc.Operations) == 0 {
		return false
	}
	for _, op := range doc.Operations {
		if op.Operation != ast.Query {
			return false
		}
	}
	return true
}

// getInLine notes when a call began to wait for its turn to renew the token.
func getInLine(ctx context.Context) {
	if st := callOf(ctx); st != nil {
		st.asked = time.Now()
	}
}

// sendRenewal sends the token request of a renewal, at most twice. Renewals run one after the other,
// so the waits of calls in line would add up. A call that stood in line for longTurn or longer sends
// its request once: its first send comes as late as a second try would.
func sendRenewal(ctx context.Context, may func(status int) bool, send func() (*http.Response, error)) (*http.Response, error) {
	st := callOf(ctx)
	late := st != nil && time.Since(st.asked) >= longTurn
	return tryTwice(ctx, func(status int) bool { return !late && may(status) }, send)
}

// spendForRenewal is called before the renewal that follows a 401. For a mutation or an upload the
// renewal has no second try: some servers answer a fault of their own with 401, perhaps after the
// mutation ran, and a second try would get the client past that fault and the mutation sent again.
func spendForRenewal(req *http.Request, body []byte) {
	if st := callOf(req.Context()); st != nil && !mayRepeat(req, body) {
		st.spent = true
	}
}

// refusedForGood says whether a refused request must not go out again: it may not be repeated, and
// this client made a second try, for any of its calls, since the call began. Without that second try
// this call, or its renewal, could have met the fault, and the request would not have gone out again.
func refusedForGood(req *http.Request, body []byte) bool {
	st := callOf(req.Context())
	if st == nil || st.tries.Load() == st.began || mayRepeat(req, body) {
		return false
	}
	st.note = noteNotAgain
	return true
}
