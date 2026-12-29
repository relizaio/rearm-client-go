package rearm_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Khan/genqlient/graphql"

	rearm "github.com/relizaio/rearm-client-go"
)

// The bounds of the second try: which statuses get one, how long the wait is, and what the deadline
// of the call and a long turn in line do to it.

func TestOnlyTheFourFaultsGetASecondTry(t *testing.T) {
	for _, code := range []int{400, 408, 429, 499, 501, 505, 506, 507, 511, 599} {
		bubble(t, fmt.Sprint(code), func(t *testing.T) {
			w := &wire{script: inOrder(map[string][]answer{gql: {status(code)}})}
			endsWith(t, rawQuery.run(context.Background(), setup{name: keyKind}.client(t, w, true)), fmt.Sprintf("status %d: ", code))
			w.want(t, map[string]int{gql: 1})
		})
	}
}

// The wait is 1 second and a random part of less than 1 second, as the times stand in the package.
func TestTheWaitIsSpreadOverOneToTwoSeconds(t *testing.T) {
	bubble(t, "", func(t *testing.T) {
		w := &wire{script: func(s sent) answer {
			if s.n%2 == 1 {
				return status(503)
			}
			return good(s)
		}}
		c := setup{name: keyKind}.client(t, w, true)
		least, most := time.Hour, time.Duration(0)
		for range 200 {
			start := time.Now()
			noError(t, rawQuery.run(context.Background(), c))
			least, most = min(least, time.Since(start)), max(most, time.Since(start))
		}
		// 200 draws leave the lowest or the highest fifth empty once in 10^19 runs
		if least < time.Second || least >= 1200*time.Millisecond || most <= 1800*time.Millisecond || most >= 2*time.Second {
			t.Errorf("the waits went from %s to %s, want all of 1s to 2s", least, most)
		}
	})
}

// A request that may not be repeated returns at once, whatever the answer says about waiting.
func TestAFaultOfAMutationIsReturnedAtOnce(t *testing.T) {
	for _, after := range []string{"", "1", "6"} {
		for _, op := range changes {
			bubble(t, op.name+" Retry-After "+after, func(t *testing.T) {
				fault := answer{status: 503, header: http.Header{"Retry-After": {after}}}
				w := &wire{script: inOrder(map[string][]answer{gql: {fault}})}
				start := time.Now()
				err := op.run(context.Background(), setup{name: keyKind}.client(t, w, true))
				if d := time.Since(start); d != 0 || err == nil || !strings.Contains(err.Error(), "503") || strings.Contains(err.Error(), "not retried") {
					t.Errorf("after %s: %v", d, err)
				}
				w.want(t, map[string]int{gql: 1})
			})
		}
	}
	// a 502 of a session refresh is not repeated either
	for _, after := range []string{"", "1", "6"} {
		bubble(t, "refresh Retry-After "+after, func(t *testing.T) {
			fault := answer{status: 502, header: http.Header{"Retry-After": {after}}}
			w := &wire{script: inOrder(map[string][]answer{token: {fault}})}
			start := time.Now()
			err := rawQuery.run(context.Background(), setup{name: sessionKind}.client(t, w, false))
			endsWith(t, err, "rearm: session refresh failed with status 502")
			if d := time.Since(start); d != 0 {
				t.Errorf("after %s", d)
			}
			w.want(t, map[string]int{token: 1})
		})
	}
}

// A wait that ends after the deadline is not begun; one that ends with it or before it is.
func TestTheDeadlineAgainstTheWait(t *testing.T) {
	for _, c := range []struct {
		left, took time.Duration
		sends      []int // at the deadline itself the second try and the deadline come together
	}{
		{time.Second - 1, 0, []int{1}},
		{time.Second, time.Second, []int{1, 2}},
		{time.Second + 1, time.Second, []int{2}},
	} {
		bubble(t, c.left.String(), func(t *testing.T) {
			noDelay(t)
			w := &wire{script: inOrder(map[string][]answer{gql: {status(503)}})}
			client := setup{name: keyKind}.client(t, w, true)
			ctx, cancel := context.WithTimeout(context.Background(), c.left)
			defer cancel()
			start := time.Now()
			err := rawQuery.run(ctx, client)
			if d := time.Since(start); d != c.took {
				t.Errorf("it returned after %s, want %s: %v", d, c.took, err)
			}
			if n := w.total(); n < c.sends[0] || n > c.sends[len(c.sends)-1] {
				t.Errorf("%d sends, want %v", n, c.sends)
			}
			if c.took == 0 {
				endsWith(t, err, "rearm: request failed with status 503: ")
			}
		})
	}
}

// A number of seconds that is far below zero is 0, not a long wait after an overflow.
func TestARetryAfterFarBelowZero(t *testing.T) {
	noDelay(t)
	for _, header := range []string{"-9223372037", "-10000000000", "-9223372036854775808"} {
		if got, again := rearm.WaitBeforeSecondTry(header, time.Now()); got != time.Second || !again {
			t.Errorf("Retry-After %q: %s %v, want 1s", header, got, again)
		}
	}
}

// What the client cannot read without an error is not repeated, even where it got something out of it.
func TestAHalfReadRequestIsNotRepeated(t *testing.T) {
	for _, c := range []struct {
		name, contentType, query string
		want                     bool
	}{
		{"whole", "application/json; charset=utf-8", "query Q { a }", true},
		{"a parameter without a value", "application/json; charset", "query Q { a }", false},
		{"a brace too many", "application/json", "query Q { a } }", false},
		{"cut off after a query", "application/json", "query Q { a } query P {", false},
	} {
		req, err := http.NewRequest(http.MethodPost, wireURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", c.contentType)
		if got := rearm.MayRepeat(req, fmt.Appendf(nil, `{"query":%q}`, c.query), false); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// Only the error of a status that has something to add is wrapped.
func TestAnErrorWithoutANoteIsNotWrapped(t *testing.T) {
	bubble(t, "", func(t *testing.T) {
		w := &wire{script: inOrder(map[string][]answer{gql: {status(501)}})}
		err := typedQuery.run(context.Background(), setup{name: keyKind}.client(t, w, true))
		if he, direct := err.(*graphql.HTTPError); !direct || he.StatusCode != 501 {
			t.Errorf("%T %v", err, err)
		}
	})
}

// The note is about the request answered last, so the second try of the token is not told after it.
func TestANoteDoesNotStayForTheNextRequest(t *testing.T) {
	bubble(t, "", func(t *testing.T) {
		w := &wire{script: inOrder(map[string][]answer{token: {status(503)}, gql: {status(400)}})}
		endsWith(t, rawQuery.run(context.Background(), setup{name: keyKind}.client(t, w, false)), "rearm: request failed with status 400: ")
		w.want(t, map[string]int{token: 2, gql: 1})
	})
}

// A call that waited longTurn or longer for its turn to renew asks once.
func TestTheTurnThatIsTooLong(t *testing.T) {
	for _, s := range fourSetups {
		for _, c := range []struct {
			waited time.Duration
			tokens int
		}{{900 * time.Millisecond, 3}, {time.Second - 1, 3}, {time.Second, 2}, {time.Second + 1, 2}} {
			bubble(t, s.String()+" "+c.waited.String(), func(t *testing.T) {
				noDelay(t)
				// the first call's renewal fails, without a second try, c.waited after the second call got in line
				const later = 10 * time.Millisecond
				w := &wire{script: inOrder(map[string][]answer{token: {{status: 501, after: later + c.waited}, status(503)}})}
				client := s.client(t, w, false)
				errs := side(func() error { return rawQuery.run(context.Background(), client) }, func() error {
					time.Sleep(later)
					return rawQuery.run(context.Background(), client)
				})
				if errs[0] == nil || (errs[1] == nil) != (c.tokens == 3) {
					t.Errorf("errors %v", errs)
				}
				w.want(t, map[string]int{token: c.tokens, gql: c.tokens - 2})
			})
		}
	}
}

// The body of an answer that is tried again is closed before the second send, and not read.
func TestTheFaultBodyIsClosedUnread(t *testing.T) {
	bubble(t, "", func(t *testing.T) {
		body := &closing{Reader: strings.NewReader("a page")}
		closedFirst := false
		w := &wire{script: func(s sent) answer {
			if s.n == 1 {
				return answer{status: 503, stream: body}
			}
			closedFirst = body.closed
			return good(s)
		}}
		noError(t, rawQuery.run(context.Background(), setup{name: keyKind}.client(t, w, true)))
		if !closedFirst || body.reads != 0 {
			t.Errorf("closed before the second send %v, read %d times", closedFirst, body.reads)
		}
	})
	bubble(t, "given up", func(t *testing.T) {
		body := &closing{Reader: strings.NewReader("a page")}
		w := &wire{script: inOrder(map[string][]answer{gql: {{status: 503, stream: body}}})}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		time.AfterFunc(300*time.Millisecond, cancel)
		start := time.Now()
		err := rawQuery.run(ctx, setup{name: keyKind}.client(t, w, true))
		if !errors.Is(err, context.Canceled) || time.Since(start) != 300*time.Millisecond || !body.closed {
			t.Errorf("%v after %s, closed %v", err, time.Since(start), body.closed)
		}
	})
}

// A poll that gets no answer says so and keeps the cause.
func TestAPollThatGetsNoAnswerKeepsTheCause(t *testing.T) {
	for _, before := range [][]answer{{{err: errWire}}, {status(503), {err: errWire}}} {
		bubble(t, fmt.Sprint(len(before)), func(t *testing.T) {
			w := &wire{script: inOrder(map[string][]answer{token: before})}
			_, err := rearm.PollDeviceLogin(context.Background(), w.hc(), wireURL, "code1")
			if !errors.Is(err, errWire) || !strings.HasPrefix(err.Error(), "rearm: poll login: ") {
				t.Errorf("%v", err)
			}
			w.want(t, map[string]int{token: len(before)})
		})
	}
}

// A nil context is what it was: the typed functions take it, with a second try, and Raw refuses it.
func TestANilContext(t *testing.T) {
	bubble(t, "typed", func(t *testing.T) {
		w := &wire{script: inOrder(map[string][]answer{gql: {status(503)}})}
		//lint:ignore SA1012 genqlient accepts it
		_, err := rearm.AgentBoardsProgrammatic(nil, setup{name: keyKind}.client(t, w, true))
		noError(t, err)
		w.want(t, map[string]int{gql: 2})
	})
	bubble(t, "Raw", func(t *testing.T) {
		w := &wire{script: good}
		//lint:ignore SA1012 the error of net/http
		_, err := rearm.Raw(nil, setup{name: keyKind}.client(t, w, true), "Q", aQuery, nil)
		if err == nil || err.Error() != "net/http: nil Context" {
			t.Errorf("%v", err)
		}
		w.want(t, map[string]int{})
	})
}
