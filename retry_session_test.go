package rearm_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	rearm "github.com/relizaio/rearm-client-go"
	"github.com/relizaio/rearm-client-go/sessiontest"
)

// The second refresh of a browser-login session, against the server's rotation rules, and the calls
// that wait for each other's renewal.

// front stands in front of a sessiontest server and decides what becomes of each refresh. It calls
// the server's handler directly, so that both live on the simulated clock.
type front struct {
	srv     *sessiontest.Server
	refresh func(n int, deliver func() *http.Response, req *http.Request) (*http.Response, error)
	mu      sync.Mutex
	n       int
	at      []time.Time
}

func (f *front) RoundTrip(req *http.Request) (*http.Response, error) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	_ = req.Body.Close()
	deliver := func() *http.Response {
		in := httptest.NewRequest(req.Method, req.URL.Path, strings.NewReader(string(body)))
		in.Header = req.Header.Clone()
		rec := httptest.NewRecorder()
		f.srv.Config.Handler.ServeHTTP(rec, in)
		return rec.Result()
	}
	if req.URL.Path != rearm.TokenPath || f.refresh == nil {
		return deliver(), nil
	}
	f.mu.Lock()
	f.n++
	n := f.n
	f.at = append(f.at, time.Now())
	f.mu.Unlock()
	return f.refresh(n, deliver, req)
}

func page(code int, body io.ReadCloser) *http.Response {
	if body == nil {
		body = io.NopCloser(strings.NewReader("<html>fault</html>"))
	}
	return &http.Response{StatusCode: code, Header: http.Header{}, Body: body, ContentLength: -1}
}

// sessionBubble gives f a client whose token is due, in front of a server of its own.
func sessionBubble(t *testing.T, name string, store bool, f func(t *testing.T, fr *front, c *rearm.Client, current func() string)) {
	t.Helper()
	t.Run(fmt.Sprintf("%s store %v", name, store), func(t *testing.T) {
		srv := sessiontest.NewServer(t, sessiontest.Options{}) // outside: its listener is not on the simulated clock
		synctest.Test(t, func(t *testing.T) {
			fr := &front{srv: srv}
			_, set := srv.Login()
			opts := []rearm.Option{rearm.WithHTTPClient(&http.Client{Transport: fr, Timeout: 60 * time.Second})}
			var ms *sessiontest.MemoryStore
			if store {
				ms = sessiontest.NewMemoryStore(set)
				opts = append(opts, rearm.WithSessionStore(ms))
			}
			c, err := rearm.NewWithSession(wireURL, set.RefreshToken, set, nil, opts...)
			if err != nil {
				t.Fatal(err)
			}
			makeDue(c, ms)
			f(t, fr, c, func() string {
				if ms != nil {
					return ms.Get().RefreshToken
				}
				return c.Tokens().RefreshToken
			})
		})
	})
}

// makeDue makes the client's access token due, in the store too, which would hand it back as fresh.
func makeDue(c *rearm.Client, ms *sessiontest.MemoryStore) {
	rearm.ExpireAccessToken(c)
	if ms != nil {
		set := ms.Get()
		set.AccessTokenExpiry = time.Now()
		ms.Set(set)
	}
}

func wantCounts(t *testing.T, srv *sessiontest.Server, refreshes, again int) {
	t.Helper()
	c := srv.Counts()
	if c.Refreshes != refreshes || c.GraceRerotations != again {
		t.Errorf("%d refreshes and %d inside the grace time, want %d and %d", c.Refreshes, c.GraceRerotations, refreshes, again)
	}
	if c.Reused != 0 || c.Revocations != 0 || c.InvalidGrants != 0 {
		t.Errorf("the session was harmed: %+v", c)
	}
}

// T-6437
func TestALostRefreshIsRepaired(t *testing.T) {
	lost := func(n int, deliver func() *http.Response, _ *http.Request) (*http.Response, error) {
		resp := deliver()
		if n == 1 {
			return page(503, nil), nil
		}
		return resp, nil
	}
	for _, store := range []bool{false, true} {
		sessionBubble(t, "lost", store, func(t *testing.T, fr *front, c *rearm.Client, current func() string) {
			fr.refresh = lost
			noError(t, call(c))
			wantCounts(t, fr.srv, 2, 1)
			if !fr.srv.IsCurrent(current()) {
				t.Error("the client does not hold the server's current token")
			}
			rearm.ExpireAccessToken(c)
			noError(t, call(c))
			if n := fr.srv.Counts().InvalidGrants; n != 0 {
				t.Errorf("%d refused refreshes", n)
			}
		})
	}
	sessionBubble(t, "slow", false, func(t *testing.T, fr *front, c *rearm.Client, _ func() string) {
		defer rearm.SetRefreshWait(time.Second)()
		fr.refresh = func(n int, deliver func() *http.Response, req *http.Request) (*http.Response, error) {
			time.Sleep(time.Second)
			return lost(n, deliver, req)
		}
		endsWith(t, call(c), "rearm: session refresh failed with status 503")
		wantCounts(t, fr.srv, 1, 0)
	})
}

// The 30 seconds between two refreshes hold by the wall clock too: the monotonic one can stand still
// while a machine sleeps.
func TestTheSecondRefreshIsBoundByTheWallClock(t *testing.T) {
	for _, c := range []struct {
		name  string
		moved time.Duration
		want  int
	}{
		{"not moved", 0, 2},
		{"slept a moment", 20 * time.Second, 2},
		{"slept three minutes", 3 * time.Minute, 1},
		{"slept to the limit", 29 * time.Second, 1}, // and 1 second of waiting
		{"set back", -time.Hour, 1},
	} {
		for _, store := range []bool{false, true} {
			sessionBubble(t, c.name, store, func(t *testing.T, fr *front, client *rearm.Client, _ func() string) {
				noDelay(t)
				var moved atomic.Int64
				defer rearm.SetWallClock(func() time.Time { return time.Now().Round(0).Add(time.Duration(moved.Load())) })()
				fr.refresh = func(n int, deliver func() *http.Response, _ *http.Request) (*http.Response, error) {
					if n == 1 {
						// the machine sleeps during the wait, after the first check
						time.AfterFunc(500*time.Millisecond, func() { moved.Store(int64(c.moved)) })
						return page(503, nil), nil
					}
					return deliver(), nil
				}
				err := call(client)
				if fr.n != c.want {
					t.Errorf("%d refreshes, want %d", fr.n, c.want)
				}
				if c.want == 2 {
					noError(t, err)
				} else {
					endsWith(t, err, "rearm: session refresh failed with status 503")
				}
			})
		}
	}
}

// T-6550
func TestASecondRefreshComesOnlyWhenTheFirstIsOver(t *testing.T) {
	for _, code := range briefFaults {
		repeated := code == 500 || code == 503
		for _, order := range []string{"at once", "after the command", "never"} {
			if repeated && order == "after the command" {
				continue // the accepted rest: a proxy whose connection broke after the request was sent
			}
			for _, store := range []bool{false, true} {
				sessionBubble(t, fmt.Sprintf("%d handled %s", code, order), store, func(t *testing.T, fr *front, c *rearm.Client, current func() string) {
					late := func() {}
					fr.refresh = func(n int, deliver func() *http.Response, _ *http.Request) (*http.Response, error) {
						if n > 1 {
							return deliver(), nil
						}
						switch order {
						case "at once":
							deliver()
						case "after the command":
							late = func() { deliver() }
						}
						return page(code, nil), nil
					}
					err := call(c)
					if repeated {
						noError(t, err)
						if fr.n != 2 {
							t.Errorf("%d refreshes, want 2", fr.n)
						}
					} else {
						endsWith(t, err, fmt.Sprintf("rearm: session refresh failed with status %d", code))
						if fr.n != 1 {
							t.Errorf("%d refreshes, want 1", fr.n)
						}
					}
					late()
					fr.srv.Advance(20 * time.Second)
					rearm.ExpireAccessToken(c)
					noError(t, call(c))
					if !fr.srv.IsCurrent(current()) {
						t.Error("the client does not hold the server's current token")
					}
					if n := fr.srv.Counts(); n.Reused+n.Revocations+n.InvalidGrants != 0 {
						t.Errorf("the session was harmed: %+v", n)
					}
				})
			}
		}
	}
}

// endless is a body that never ends; Close stops a read.
type endless struct{ closed chan struct{} }

func (e *endless) Read([]byte) (int, error) { <-e.closed; return 0, errors.New("closed") }
func (e *endless) Close() error             { close(e.closed); return nil }

// T-6551
func TestAStalledBodyDoesNotHoldTheSecondRefresh(t *testing.T) {
	for _, store := range []bool{false, true} {
		sessionBubble(t, "", store, func(t *testing.T, fr *front, c *rearm.Client, _ func() string) {
			noDelay(t)
			fr.refresh = func(n int, deliver func() *http.Response, _ *http.Request) (*http.Response, error) {
				resp := deliver()
				if n == 1 {
					return page(503, &endless{closed: make(chan struct{})}), nil
				}
				return resp, nil
			}
			noError(t, call(c))
			wantCounts(t, fr.srv, 2, 1)
			if d := fr.at[1].Sub(fr.at[0]); d != time.Second {
				t.Errorf("the second refresh went out after %s", d)
			}
		})
	}
}

// T-6552
func TestTheSecondRefreshIsCheckedRightBeforeItIsSent(t *testing.T) {
	sessionBubble(t, "", false, func(t *testing.T, fr *front, c *rearm.Client, _ func() string) {
		defer rearm.SetRefreshWait(500 * time.Millisecond)()
		body := &closing{Reader: strings.NewReader("a short page")}
		fr.refresh = func(int, func() *http.Response, *http.Request) (*http.Response, error) { return page(503, body), nil }
		endsWith(t, call(c), "rearm: session refresh failed with status 503")
		if fr.n != 1 {
			t.Errorf("%d refreshes, want 1", fr.n)
		}
		if !body.eof || !body.closed || body.readAfterClose {
			t.Errorf("read to its end %v, closed %v, read after that %v", body.eof, body.closed, body.readAfterClose)
		}
	})
}

// T-6446
func TestTheStoreIsReleasedWhenTheRefreshWaitIsOver(t *testing.T) {
	hang := answer{status: 200, after: time.Hour}
	bubble(t, "session", func(t *testing.T) {
		defer rearm.SetRefreshWait(5 * time.Second)()
		w := &wire{script: inOrder(map[string][]answer{token: {status(503), hang}})}
		store := sessiontest.NewMemoryStore(rearm.SessionTokens{RefreshToken: "rt0"})
		err := rawQuery.run(context.Background(), setup{name: sessionKind}.client(t, w, false, rearm.WithSessionStore(store)))
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("error %v", err)
		}
		if h := store.Holds(); len(h) != 1 || h[0].End.Sub(h[0].Start) != 5*time.Second {
			t.Errorf("the lock was held %+v, want once for 5s", h)
		}
		w.want(t, map[string]int{token: 2})
	})
	bubble(t, "key", func(t *testing.T) {
		defer rearm.SetRefreshWait(5 * time.Second)()
		w := &wire{script: inOrder(map[string][]answer{token: {status(503), hang}})}
		store := sessiontest.NewMemoryTokenStore(rearm.SessionTokens{})
		start := time.Now()
		err := rawQuery.run(context.Background(), setup{name: keyKind}.client(t, w, false, rearm.WithTokenStore(store)))
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != 5*time.Second {
			t.Errorf("error %v after %s", err, time.Since(start))
		}
		store.Hold()() // hangs, and the test ends in a deadlock, when the lock was not given back
		w.want(t, map[string]int{token: 2})
	})
}

// side runs calls side by side and returns their errors in order.
func side(calls ...func() error) []error {
	errs := make([]error, len(calls))
	var wg sync.WaitGroup
	for i, f := range calls {
		wg.Add(1)
		go func() { defer wg.Done(); errs[i] = f() }()
	}
	wg.Wait()
	return errs
}

func tenOf(f func(i int) error) []func() error {
	out := make([]func() error, 10)
	for i := range out {
		out[i] = func() error { return f(i) }
	}
	return out
}

func failures(errs []error) (failed, noted int) {
	for _, err := range errs {
		if err != nil {
			failed++
			if strings.Contains(err.Error(), twice) {
				noted++
			}
		}
	}
	return failed, noted
}

// heldBack makes the first answer of a kind take a moment, so that all calls have started and wait.
func heldBack(kind string, script func(sent) answer) func(sent) answer {
	return func(s sent) answer {
		a := script(s)
		if s.kind == kind && s.n == 1 {
			a.after = 50 * time.Millisecond
		}
		return a
	}
}

// T-6445
func TestClientsOnOneStoreShareTheSecondTry(t *testing.T) {
	three := func(t *testing.T, w *wire) (time.Duration, []error) {
		store := sessiontest.NewMemoryTokenStore(rearm.SessionTokens{})
		var calls []func() error
		for range 3 {
			c := setup{name: keyKind}.client(t, w, false, rearm.WithTokenStore(store))
			calls = append(calls, func() error { return rawQuery.run(context.Background(), c) })
		}
		start := time.Now()
		errs := side(calls...)
		return time.Since(start), errs
	}
	bubble(t, "brief", func(t *testing.T) {
		w := &wire{script: heldBack(token, inOrder(map[string][]answer{token: {status(503)}}))}
		_, errs := three(t, w)
		if failed, _ := failures(errs); failed != 0 {
			t.Errorf("errors %v", errs)
		}
		w.want(t, map[string]int{token: 2, gql: 3})
	})
	bubble(t, "lasting", func(t *testing.T) {
		w := &wire{script: heldBack(token, func(sent) answer { return status(503) })}
		took, errs := three(t, w)
		if failed, noted := failures(errs); failed != 3 || noted != 1 {
			t.Errorf("errors %v", errs)
		}
		w.want(t, map[string]int{token: 4})
		if took > 3*time.Second {
			t.Errorf("it took %s", took)
		}
	})
}

// T-6553
func TestCallsThatWaitedForARenewalAskOnce(t *testing.T) {
	for _, s := range fourSetups {
		for _, brokenSecond := range []bool{false, true} {
			bubble(t, fmt.Sprintf("%s broken second try %v", s, brokenSecond), func(t *testing.T) {
				noDelay(t)
				w := &wire{script: heldBack(token, func(s sent) answer {
					if brokenSecond && s.n == 2 {
						return answer{err: errWire}
					}
					return status(503)
				})}
				c := s.client(t, w, false)
				start := time.Now()
				errs := side(tenOf(func(int) error { return rawQuery.run(context.Background(), c) })...)
				failed, noted := failures(errs)
				if want := map[bool]int{false: 1, true: 0}[brokenSecond]; failed != 10 || noted != want {
					t.Errorf("%d errors, %d with the note: %v", failed, noted, errs)
				}
				w.want(t, map[string]int{token: 11})
				if d := time.Since(start); d >= 2*time.Second {
					t.Errorf("it took %s, two waits", d)
				}
				endsWith(t, rawQuery.run(context.Background(), c), "failed with status 503"+twice)
				w.want(t, map[string]int{token: 13})
			})
		}
	}
}

// T-6554
func TestCallsThatWaitedAdoptTheSecondTry(t *testing.T) {
	for _, s := range fourSetups {
		bubble(t, s.String()+" brief", func(t *testing.T) {
			noDelay(t)
			w := &wire{script: heldBack(token, inOrder(map[string][]answer{token: {status(503)}}))}
			c := s.client(t, w, false)
			if errs := side(tenOf(func(int) error { return rawQuery.run(context.Background(), c) })...); errors.Join(errs...) != nil {
				t.Errorf("errors %v", errs)
			}
			w.want(t, map[string]int{token: 2, gql: 10})
		})
		for _, how := range []string{"cancelled", "deadline"} {
			bubble(t, s.String()+" the first is given up, "+how, func(t *testing.T) {
				noDelay(t)
				w := &wire{script: heldBack(token, inOrder(map[string][]answer{token: {status(503), status(503)}}))}
				c := s.client(t, w, false)
				ctx, cancel := context.WithCancel(context.Background())
				if how == "deadline" {
					ctx, cancel = context.WithTimeout(context.Background(), 800*time.Millisecond)
				}
				defer cancel()
				errs := side(tenOf(func(i int) error {
					if i == 0 {
						if how == "cancelled" {
							time.AfterFunc(300*time.Millisecond, cancel)
						}
						return rawQuery.run(ctx, c)
					}
					time.Sleep(10 * time.Millisecond)
					return rawQuery.run(context.Background(), c)
				})...)
				if errs[0] == nil || errors.Join(errs[1:]...) != nil {
					t.Errorf("errors %v", errs)
				}
				w.want(t, map[string]int{token: 3, gql: 9})
			})
		}
	}
}

// T-6555
func TestSecondTriesOfQueriesRunSideBySide(t *testing.T) {
	bubble(t, "", func(t *testing.T) {
		w := &wire{script: func(s sent) answer {
			if s.n <= 10 {
				return status(503)
			}
			return good(s)
		}}
		c := setup{name: keyKind}.client(t, w, true)
		start := time.Now()
		if errs := side(tenOf(func(int) error { return rawQuery.run(context.Background(), c) })...); errors.Join(errs...) != nil {
			t.Errorf("errors %v", errs)
		}
		w.want(t, map[string]int{gql: 20})
		if d := time.Since(start); d >= 2*time.Second {
			t.Errorf("it took %s", d)
		}
	})
}

// T-6556
func TestClientsThatWaitedForTheLockAskOnce(t *testing.T) {
	for _, kind := range []string{keyKind, sessionKind} {
		bubble(t, kind, func(t *testing.T) {
			noDelay(t)
			w := &wire{script: heldBack(token, func(sent) answer { return status(503) })}
			opt := rearm.WithTokenStore(sessiontest.NewMemoryTokenStore(rearm.SessionTokens{}))
			if kind == sessionKind {
				opt = rearm.WithSessionStore(sessiontest.NewMemoryStore(rearm.SessionTokens{RefreshToken: "rt0"}))
			}
			errs := side(tenOf(func(int) error {
				return rawQuery.run(context.Background(), setup{name: kind}.client(t, w, false, opt))
			})...)
			if failed, noted := failures(errs); failed != 10 || noted != 1 {
				t.Errorf("errors %v", errs)
			}
			w.want(t, map[string]int{token: 11})
		})
	}
}
