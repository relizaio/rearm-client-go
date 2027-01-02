package rearm_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	rearm "github.com/relizaio/rearm-client-go"
)

// The token requests: which answer of theirs is a verdict on the credential, what both tries carry,
// and the two clocks of the second refresh.

func TestFrom500OnATokenAnswerIsNoVerdict(t *testing.T) {
	words := map[string]string{keyKind: "token exchange", sessionKind: "session refresh", identityKind: "assertion exchange"}
	for _, code := range []int{499, 500, 501} {
		note, sends := "", 1
		if code == 500 {
			note, sends = twice, 2
		}
		for kind, what := range words {
			bubble(t, fmt.Sprintf("%s %d", kind, code), func(t *testing.T) {
				w := &wire{script: func(sent) answer { return answer{status: code, body: `{"error":"x","error_description":"y"}`} }}
				err := rawQuery.run(context.Background(), setup{name: kind}.client(t, w, false))
				var se *rearm.SessionError
				var ae *rearm.AssertionError
				if code >= 500 {
					endsWith(t, err, fmt.Sprintf("rearm: %s failed with status %d%s", what, code, note))
					if errors.As(err, &se) || errors.As(err, &ae) {
						t.Errorf("%v reads as a refused credential", err)
					}
				} else if kind == keyKind {
					endsWith(t, err, "rearm: token exchange failed: x: y")
				} else if !errors.As(err, &se) && !errors.As(err, &ae) {
					t.Errorf("%v is no refusal", err)
				}
				w.want(t, map[string]int{token: sends})
			})
		}
		bubble(t, fmt.Sprintf("poll %d", code), func(t *testing.T) {
			w := &wire{script: func(sent) answer { return answer{status: code, body: `{"error":"authorization_pending"}`} }}
			got, err := rearm.PollDeviceLogin(context.Background(), w.hc(), wireURL, "code1")
			if err != nil {
				t.Fatal(err)
			}
			status, words := rearm.DevicePending, ""
			if code >= 500 {
				status, words = rearm.DeviceInvalid, fmt.Sprintf("unexpected response (status %d)%s", code, note)
			}
			if got.Status != status || got.Description != words {
				t.Errorf("%s %q, want %s %q", got.Status, got.Description, status, words)
			}
			w.want(t, map[string]int{token: sends})
		})
	}
}

func TestBothTriesOfATokenRequestCarryTheSameHeaders(t *testing.T) {
	check := func(t *testing.T, w *wire, userAgent string) {
		t.Helper()
		if len(w.of(token)) != 2 {
			t.Fatalf("%d token requests, want 2", len(w.of(token)))
		}
		for i, r := range w.of(token) {
			if userAgent != "" && r.header.Get("User-Agent") != userAgent {
				t.Errorf("try %d: User-Agent %q", i+1, r.header.Get("User-Agent"))
			}
			if got := r.header.Get("Content-Type"); got != "application/x-www-form-urlencoded" {
				t.Errorf("try %d: Content-Type %q", i+1, got)
			}
			if got := r.header.Get("Accept"); got != "application/json" {
				t.Errorf("try %d: Accept %q", i+1, got)
			}
		}
	}
	for _, kind := range []string{keyKind, sessionKind, identityKind} {
		bubble(t, kind, func(t *testing.T) {
			w := &wire{script: inOrder(map[string][]answer{token: {status(503)}})}
			noError(t, rawQuery.run(context.Background(), setup{name: kind}.client(t, w, false, rearm.WithUserAgent("probe/1"))))
			check(t, w, "probe/1")
		})
	}
	bubble(t, "poll", func(t *testing.T) {
		w := &wire{script: inOrder(map[string][]answer{token: {status(503)}})}
		_, err := rearm.PollDeviceLogin(context.Background(), w.hc(), wireURL, "code1")
		noError(t, err)
		check(t, w, "")
	})
}

func TestATypedQueryOfEveryClientGetsASecondTry(t *testing.T) {
	for _, kind := range []string{keyKind, sessionKind, identityKind} {
		bubble(t, kind, func(t *testing.T) {
			w := &wire{script: inOrder(map[string][]answer{gql: {status(503)}})}
			noError(t, typedQuery.run(context.Background(), setup{name: kind}.client(t, w, true)))
			if n := len(w.of(gql)); n != 2 {
				t.Errorf("%d sends, want 2", n)
			}
		})
	}
}

// The second refresh goes out when both clocks have moved less than 30 seconds since the first one
// was sent. Each clock is at its bound here while the other one is not.
func TestEachClockBoundsTheSecondRefresh(t *testing.T) {
	const ns = time.Nanosecond
	for _, c := range []struct {
		name  string
		takes time.Duration // the first answer; the wait after it is 1 second
		wall  time.Duration // how far the wall clock has moved when it is there
		sends int
	}{
		{"both below", 29*time.Second - ns, 0, 2},
		{"monotonic at 30s", 29 * time.Second, 0, 1},
		{"monotonic above", 29*time.Second + ns, 0, 1},
		{"monotonic far above", 59 * time.Second, 0, 1},
		{"wall set back a little", 0, -ns, 1},
		{"wall not moved", 0, 0, 2},
		{"wall below", 0, 30*time.Second - ns, 2},
		{"wall at 30s", 0, 30 * time.Second, 1},
		{"wall above", 0, 30*time.Second + ns, 1},
	} {
		bubble(t, c.name, func(t *testing.T) {
			noDelay(t)
			var moved atomic.Int64
			base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
			t.Cleanup(rearm.SetWallClock(func() time.Time { return base.Add(time.Duration(moved.Load())) }))
			w := &wire{script: func(s sent) answer {
				if s.kind == token && s.n == 1 {
					moved.Store(int64(c.wall))
					return answer{status: 503, after: c.takes}
				}
				return good(s)
			}}
			client := setup{name: sessionKind}.client(t, w, false, rearm.WithHTTPClient(&http.Client{Transport: w, Timeout: time.Hour}))
			err := rawQuery.run(context.Background(), client)
			if n := len(w.of(token)); n != c.sends || (err == nil) != (c.sends == 2) {
				t.Errorf("%d refreshes, want %d: %v", n, c.sends, err)
			}
		})
	}
}

// The wall clock has no monotonic reading, which would stand in for it in a subtraction.
func TestTheWallClockCarriesNoMonotonicReading(t *testing.T) {
	if now := rearm.WallClockNow(); now != now.Round(0) {
		t.Errorf("%s has a monotonic reading", now)
	}
}
