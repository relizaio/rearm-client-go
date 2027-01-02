package rearm_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Khan/genqlient/graphql"

	rearm "github.com/relizaio/rearm-client-go"
)

// A mutation or an upload that is refused with a 401 goes out again only where it did without a
// second try. The answers of two calls take different times here, so that chance does not decide who
// renews first, and nothing goes to /graphql: the client holds a mutex during that handshake, and the
// simulated clock stands still while a goroutine waits for one.

// T-6557
func TestAnUploadOnTheLongestPathOfAnIdentityClient(t *testing.T) {
	bubble(t, "", func(t *testing.T) {
		w := &wire{script: inOrder(map[string][]answer{schema: {{status: 200, body: packingSchema}},
			token: {status(503)}, gql: {{status: 200, body: fieldUnknown}}})}
		noError(t, packedUpload.run(context.Background(), setup{name: identityKind}.client(t, w, false)))
		w.want(t, map[string]int{schema: 1, token: 2, gql: 2})
		first, raw := w.of(gql)[0].body, w.of(gql)[1].body
		if !strings.Contains(first, `"fileCompression":"GZIP"`) || strings.Contains(raw, "fileCompression") {
			t.Error("want a compressed upload and then a raw one")
		}
	})
}

// T-6558
func TestTheRenewalAfterARefusedMutationHasNoSecondTry(t *testing.T) {
	words := map[string]string{keyKind: "rearm: token exchange", sessionKind: "rearm: session refresh"}
	for _, s := range fourSetups {
		for _, op := range changes {
			bubble(t, s.String()+" "+op.name, func(t *testing.T) {
				w := &wire{script: inOrder(map[string][]answer{gql: {status(401)}, token: {status(503)}})}
				endsWith(t, op.run(context.Background(), s.client(t, w, true)), words[s.name]+" failed with status 503")
				w.want(t, map[string]int{gql: 1, token: 1})
			})
		}
		bubble(t, s.String()+" query", func(t *testing.T) {
			w := &wire{script: inOrder(map[string][]answer{gql: {status(401)}, token: {status(503)}})}
			noError(t, rawQuery.run(context.Background(), s.client(t, w, true)))
			w.want(t, map[string]int{gql: 2, token: 2})
		})
	}
}

// notSentAgain checks the error of a mutation that was refused and not sent again.
func notSentAgain(t *testing.T, op operation, err error) {
	t.Helper()
	if op.name == typedChange.name {
		var he *graphql.HTTPError
		if !errors.As(err, &he) || he.StatusCode != 401 || err.Error() != he.Error()+notAgain || !strings.Contains(err.Error(), "the page") {
			t.Errorf("%T %v", err, err)
		}
		return
	}
	var se *rearm.StatusError
	if want := "rearm: request failed with status 401" + notAgain + ": the page"; !errors.As(err, &se) || se.StatusCode != 401 || err.Error() != want {
		t.Errorf("%T %v, want %q", err, err, want)
	}
}

var refused = answer{status: 401, body: "the page"}

// T-6559
func TestAMutationIsNotSentAgainAfterASecondTry(t *testing.T) {
	for _, s := range []setup{{name: keyKind}, {name: sessionKind}} {
		for _, op := range changes {
			bubble(t, s.name+" "+op.name, func(t *testing.T) {
				w := &wire{script: inOrder(map[string][]answer{token: {status(503)}, gql: {refused}})}
				c := s.client(t, w, false)
				notSentAgain(t, op, op.run(context.Background(), c))
				w.want(t, map[string]int{token: 3, gql: 1})
				noError(t, op.run(context.Background(), c))
				w.want(t, map[string]int{token: 3, gql: 2})
				if got := w.of(gql)[1].auth(); got != "Bearer at3" {
					t.Errorf("the next call went out with %q", got)
				}
			})
		}
		bubble(t, s.name+" compressed upload", func(t *testing.T) {
			w := &wire{script: inOrder(map[string][]answer{schema: {{status: 200, body: packingSchema}},
				token: {status(503)}, gql: {{status: 200, body: fieldUnknown}, refused}})}
			notSentAgain(t, packedUpload, packedUpload.run(context.Background(), s.client(t, w, false)))
			w.want(t, map[string]int{schema: 1, token: 3, gql: 2})
		})
	}
	bubble(t, "GraphQL errors keep their text", func(t *testing.T) {
		w := &wire{script: inOrder(map[string][]answer{token: {status(503)}, gql: {{status: 401, body: `{"errors":[{"message":"no"}]}`}}})}
		if err := rawChange.run(context.Background(), setup{name: keyKind}.client(t, w, false)); err == nil || err.Error() != "rearm: no" {
			t.Errorf("%v", err)
		}
	})
	// an old server, where the key goes out as Basic: a 401 and a 403 alike, on both endpoints
	for _, code := range []int{401, 403} {
		page := answer{status: code, body: "the page"}
		text := fmt.Sprintf("rearm: request failed with status %d%s: the page", code, notAgain)
		bubble(t, fmt.Sprintf("Basic %d", code), func(t *testing.T) {
			w := &wire{script: inOrder(map[string][]answer{token: {status(503), status(404)}, gql: {page, page}})}
			c := setup{name: keyKind}.client(t, w, false)
			endsWith(t, rawChange.run(context.Background(), c), text)
			w.want(t, map[string]int{token: 2, gql: 1})
			noError(t, rawChange.run(context.Background(), c)) // the next call takes the way to /graphql
			w.want(t, map[string]int{token: 2, gql: 2, csrf: 1, legacy: 1})
		})
		bubble(t, fmt.Sprintf("legacy %d", code), func(t *testing.T) {
			w := &wire{script: inOrder(map[string][]answer{token: {status(503), status(404)}, gql: {status(404)}, legacy: {page}})}
			endsWith(t, rawChange.run(context.Background(), setup{name: keyKind}.client(t, w, false)), text)
			w.want(t, map[string]int{token: 2, gql: 1, csrf: 1, legacy: 1})
		})
	}
}

// T-6560
func TestAMutationIsNotSentAgainAfterTheSecondTryOfAnotherCall(t *testing.T) {
	slow := func(a answer, d time.Duration) answer { a.after = d; return a }
	const ms = time.Millisecond
	for _, c := range []struct {
		name   string
		held   bool
		tokens []answer
		query  []answer // of the query; the mutation gets refused, then good answers
		change time.Duration
		begins time.Duration // when the mutation begins
		cancel bool
	}{
		{name: "a: its token comes from the second try", tokens: []answer{slow(status(503), 20*ms)}},
		{name: "b: the second try fails too", tokens: []answer{slow(status(503), 20*ms), status(503)}},
		{name: "c: the second try is given up", tokens: []answer{slow(status(503), 20*ms)}, cancel: true},
		{name: "d: the second try is in the renewal", held: true, tokens: []answer{slow(status(503), 20*ms)}, query: []answer{status(401)}},
		{name: "e: the second try is the query's own", held: true, query: []answer{status(503), status(401)}, change: 3 * time.Second},
		{name: "f: it begins during the wait", tokens: []answer{slow(status(503), 20*ms)}, begins: 500 * ms},
	} {
		for _, s := range []setup{{name: keyKind}, {name: sessionKind}} {
			for _, op := range changes {
				bubble(t, c.name+" "+s.name+" "+op.name, func(t *testing.T) {
					queries, changed := 0, 0
					w := &wire{script: func(s sent) answer {
						switch {
						case s.kind == token:
							return inOrder(map[string][]answer{token: c.tokens})(s)
						case s.isChange():
							if changed++; changed == 1 {
								return slow(refused, max(c.change, 30*ms))
							}
							return good(s)
						}
						if queries++; queries <= len(c.query) {
							return slow(c.query[queries-1], 15*ms)
						}
						return good(s)
					}}
					client := s.client(t, w, c.held)
					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()
					if c.cancel {
						time.AfterFunc(300*ms, cancel)
					}
					errs := side(
						func() error { return rawQuery.run(ctx, client) },
						func() error {
							time.Sleep(max(c.begins, 10*ms))
							return op.run(context.Background(), client)
						})
					notSentAgain(t, op, errs[1])
					if n := w.changes(); n != 1 {
						t.Errorf("the mutation was sent %d times", n)
					}
					sends := w.total()
					noError(t, op.run(context.Background(), client))
					if w.total() != sends+1 {
						t.Errorf("the next call needed %d requests", w.total()-sends)
					}
				})
			}
		}
	}
}

// T-6561
func TestARefusedTokenIsRenewedAndTheMutationSentAgain(t *testing.T) {
	for _, s := range []setup{{name: keyKind}, {name: sessionKind}} {
		for _, op := range changes {
			bubble(t, s.name+" "+op.name, func(t *testing.T) {
				w := &wire{script: func(s sent) answer {
					if s.auth() == "Bearer held" {
						return answer{status: 401, after: time.Duration(s.n) * 10 * time.Millisecond}
					}
					return good(s)
				}}
				c := s.client(t, w, true)
				run := func() error { return op.run(context.Background(), c) }
				if errs := side(run, run); errors.Join(errs...) != nil {
					t.Errorf("errors %v", errs)
				}
				w.want(t, map[string]int{token: 1, gql: 4})
			})
			bubble(t, s.name+" "+op.name+" after a second try", func(t *testing.T) {
				refuse := false
				w := &wire{script: func(s sent) answer {
					if s.kind == token && s.n == 1 {
						return status(503)
					}
					if refuse && s.auth() == "Bearer at2" {
						return status(401)
					}
					return good(s)
				}}
				c := s.client(t, w, false)
				noError(t, rawQuery.run(context.Background(), c))
				refuse = true
				noError(t, op.run(context.Background(), c))
				if n := w.changes(); n != 2 {
					t.Errorf("the mutation was sent %d times, want 2", n)
				}
				w.want(t, map[string]int{token: 3, gql: 3})
			})
		}
	}
}

// T-6562. Every sequence of answers is played with the client and with one that has WithoutRetry,
// the client as it was before there was a second try.
func TestNoMutationGoesOutMoreOftenThanWithoutTheSecondTry(t *testing.T) {
	type shape struct {
		s      setup
		held   bool
		beside string // the call that begins 10 ms earlier: "", "query Q", "mutation B"
		slow   bool   // the mutation is answered after 3 seconds
	}
	play := func(t *testing.T, sh shape, script map[string]string, opts ...rearm.Option) (sends map[string]int, lacks string) {
		sends = map[string]int{}
		w := &wire{}
		w.script = func(s sent) answer {
			key, after := token, 5*time.Millisecond
			if s.kind != token {
				for _, call := range []string{"query Q", "mutation A", "mutation B"} {
					if strings.Contains(s.body, call) {
						key = call
					}
				}
				if after = 7 * time.Millisecond; key == "mutation A" {
					if after = 23 * time.Millisecond; sh.slow {
						after = 3 * time.Second
					}
				}
			}
			if lacks != "" {
				return answer{err: errWire}
			}
			sends[key]++
			key = fmt.Sprintf("%s #%d", key, sends[key])
			a := answer{after: after}
			switch script[key] {
			case "":
				lacks = key
				return answer{err: errWire}
			case "error":
				a.err = errWire
			case "200":
				a = good(s)
				a.after = after
			case "401":
				a.status = 401
			case "503":
				a.status = 503
			}
			return a
		}
		synctest.Test(t, func(t *testing.T) {
			c := sh.s.client(t, w, sh.held, opts...)
			run := func(doc string) { _, _ = rearm.Raw(context.Background(), c, "", doc+" { a }", nil) }
			if sh.beside == "" {
				run("mutation A")
				return
			}
			side(func() error { run(sh.beside); return nil }, func() error {
				time.Sleep(10 * time.Millisecond)
				run("mutation A")
				return nil
			})
		})
		return sends, lacks
	}
	sequences := 0
	var explore func(t *testing.T, sh shape, script map[string]string)
	explore = func(t *testing.T, sh shape, script map[string]string) {
		now, lacks := play(t, sh, script)
		var before map[string]int
		if lacks == "" {
			before, lacks = play(t, sh, script, rearm.WithoutRetry())
		}
		if lacks != "" {
			answers := []string{"200", "401", "503"}
			if strings.HasPrefix(lacks, token) {
				answers = []string{"200", "503", "error"}
			}
			for _, a := range answers {
				script[lacks] = a
				explore(t, sh, script)
			}
			delete(script, lacks)
			return
		}
		sequences++
		for _, call := range []string{"mutation A", "mutation B"} {
			if now[call] > max(before[call], 1) {
				t.Errorf("%+v: %s went out %d times, %d without the second try: %v", sh, call, now[call], before[call], script)
			}
		}
	}
	for _, name := range []string{keyKind, sessionKind} {
		for _, held := range []bool{false, true} {
			for _, beside := range []string{"", "query Q", "mutation B"} {
				for _, slow := range []bool{false, true} {
					explore(t, shape{setup{name: name}, held, beside, slow}, map[string]string{})
				}
			}
		}
	}
	t.Logf("%d sequences", sequences)
	if sequences < 1000 {
		t.Errorf("only %d sequences were played", sequences)
	}
}
