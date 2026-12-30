package rearm_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	rearm "github.com/relizaio/rearm-client-go"
)

// After a refusal: which answer the caller gets, what happens to its body, and which token the next
// renewal replaces.

// A 404 shows that nobody handled the request, so the mutation goes on to /graphql also after a
// second try.
func TestAMissingEndpointIsNoRefusalAfterASecondTry(t *testing.T) {
	for _, op := range changes {
		bubble(t, op.name, func(t *testing.T) {
			w := &wire{script: inOrder(map[string][]answer{token: {status(503), status(404)}, gql: {status(404)}})}
			noError(t, op.run(context.Background(), setup{name: keyKind}.client(t, w, false)))
			w.want(t, map[string]int{token: 2, gql: 1, csrf: 1, legacy: 1})
		})
	}
}

func TestARefusedBodyIsReadAndClosedBeforeTheRenewal(t *testing.T) {
	for _, kind := range []string{keyKind, sessionKind} {
		for _, op := range []operation{rawQuery, rawChange} {
			bubble(t, kind+" "+op.name, func(t *testing.T) {
				body := &closing{Reader: strings.NewReader("the page")}
				done := false
				w := &wire{script: func(s sent) answer {
					if s.kind == token {
						done = body.eof && body.closed && !body.readAfterClose
					}
					if s.kind == gql && s.n == 1 {
						return answer{status: 401, stream: body}
					}
					return good(s)
				}}
				noError(t, op.run(context.Background(), setup{name: kind}.client(t, w, true)))
				if !done {
					t.Errorf("at the token request: read to its end %v, closed %v", body.eof, body.closed)
				}
				w.want(t, map[string]int{gql: 2, token: 1})
			})
		}
	}
}

// The refusal that the caller gets keeps its first MiB.
func TestTheFirstMiBOfARefusalIsKept(t *testing.T) {
	const mib = 1 << 20
	for _, kind := range []string{keyKind, sessionKind} {
		for _, size := range []int{mib - 1, mib, mib + 1} {
			bubble(t, fmt.Sprintf("%s %d", kind, size), func(t *testing.T) {
				page := answer{status: 401, body: strings.Repeat("~", size)}
				w := &wire{script: inOrder(map[string][]answer{token: {status(503)}, gql: {page}})}
				err := typedChange.run(context.Background(), setup{name: kind}.client(t, w, false))
				if err == nil {
					t.Fatal("the call passed")
				}
				if got := strings.Count(err.Error(), "~"); got != min(size, mib) {
					t.Errorf("%d bytes of the body, want %d", got, min(size, mib))
				}
			})
		}
	}
}

// overstated announces a far longer body than a refusal has.
type overstated struct{ w *wire }

func (o overstated) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := o.w.RoundTrip(req)
	if err == nil && resp.StatusCode == 401 {
		resp.ContentLength = 1 << 30
	}
	return resp, err
}

// The kept refusal has the length of what was kept, not the one the server announced.
func TestTheKeptRefusalHasItsOwnLength(t *testing.T) {
	bubble(t, "", func(t *testing.T) {
		w := &wire{script: inOrder(map[string][]answer{token: {status(503)}, gql: {refused}})}
		c := setup{name: keyKind}.client(t, w, false, rearm.WithHTTPClient(&http.Client{Transport: overstated{w}}))
		notSentAgain(t, rawChange, rawChange.run(context.Background(), c))
	})
}

// A query that was tried twice used the newer token for its second send. When that one is refused,
// the client renews it, and not the older one that the first send carried.
func TestARefusedSecondTryRenewsTheTokenItCarried(t *testing.T) {
	for _, kind := range []string{keyKind, sessionKind} {
		bubble(t, kind, func(t *testing.T) {
			noDelay(t)
			first := true
			w := &wire{script: func(s sent) answer {
				switch {
				case s.kind == gql && strings.Contains(s.body, "query A"):
					if first {
						first = false
						return status(503)
					}
					if s.auth() == "Bearer at1" {
						return status(401)
					}
				case s.kind == gql && s.auth() == "Bearer held":
					return status(401)
				}
				return good(s)
			}}
			c := setup{name: kind}.client(t, w, true)
			call := func(name string) error {
				_, err := rearm.Raw(context.Background(), c, name, "query "+name+" { __typename }", nil)
				return err
			}
			errs := side(func() error { return call("A") }, func() error {
				time.Sleep(100 * time.Millisecond)
				return call("B")
			})
			noError(t, errors.Join(errs...))
			w.want(t, map[string]int{gql: 5, token: 2})
		})
	}
}

// A compressed upload that the server refuses goes out again raw. Both sends are one call, with one
// second try for whatever it has to ask.
func TestTheRawSendOfAnUploadHasNoSecondTryOfItsOwn(t *testing.T) {
	bubble(t, "", func(t *testing.T) {
		// a token that is good for 61 seconds, and a first upload that takes 2 minutes
		short := answer{status: 200, body: `{"access_token":"at2","expires_in":121}`}
		w := &wire{script: inOrder(map[string][]answer{schema: {{status: 200, body: packingSchema}},
			token: {status(503), short, status(503)}, gql: {{status: 200, body: fieldUnknown, after: 2 * time.Minute}}})}
		c := setup{name: keyKind}.client(t, w, false, rearm.WithHTTPClient(&http.Client{Transport: w, Timeout: time.Hour}))
		endsWith(t, packedUpload.run(context.Background(), c), "rearm: token exchange failed with status 503")
		w.want(t, map[string]int{schema: 1, token: 3, gql: 1})
	})
}

// A second try counts when it is over. One that is still waited for has given the client nothing that
// a refused mutation could use, so that mutation goes out again as it did before.
func TestAnUnansweredSecondTryDoesNotStopTheMutation(t *testing.T) {
	bubble(t, "", func(t *testing.T) {
		noDelay(t)
		queries, changed := 0, 0
		w := &wire{script: func(s sent) answer {
			switch {
			case s.isChange():
				if changed++; changed == 1 {
					return answer{status: 401, after: 3 * time.Second}
				}
			case s.kind == gql:
				if queries++; queries == 1 {
					return status(503)
				}
				return answer{status: 200, body: `{"data":{}}`, after: 10 * time.Second}
			}
			return good(s)
		}}
		c := setup{name: keyKind}.client(t, w, true)
		errs := side(func() error { return rawQuery.run(context.Background(), c) }, func() error {
			time.Sleep(10 * time.Millisecond)
			return rawChange.run(context.Background(), c)
		})
		noError(t, errors.Join(errs...))
		if n := w.changes(); n != 2 {
			t.Errorf("the mutation was sent %d times, want 2", n)
		}
	})
}
