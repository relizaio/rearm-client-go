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
	"testing"
	"time"

	"github.com/Khan/genqlient/graphql"

	rearm "github.com/relizaio/rearm-client-go"
	"github.com/relizaio/rearm-client-go/sessiontest"
)

// One second try after a brief server fault: which requests get it, what the caller reads, and how
// many requests a call can cause.

var briefFaults = []int{500, 502, 503, 504}

// T-6430
func TestAKeyExchangeGetsASecondTry(t *testing.T) {
	for _, code := range briefFaults {
		bubble(t, fmt.Sprint(code), func(t *testing.T) {
			w := &wire{script: inOrder(map[string][]answer{token: {status(code)}})}
			start := time.Now()
			noError(t, rawQuery.run(context.Background(), setup{name: keyKind}.client(t, w, false)))
			w.want(t, map[string]int{token: 2, gql: 1})
			if d := time.Since(start); d < time.Second || d >= 2*time.Second {
				t.Errorf("the second try came after %s, want 1 to 2 seconds", d)
			}
		})
	}
}

// T-6431
func TestAKeyExchangeThatFailsTwice(t *testing.T) {
	for _, op := range []operation{rawQuery, typedQuery} {
		bubble(t, op.name, func(t *testing.T) {
			w := &wire{script: inOrder(map[string][]answer{token: {status(503), status(503)}})}
			c := setup{name: keyKind}.client(t, w, false)
			endsWith(t, op.run(context.Background(), c), "rearm: token exchange failed with status 503"+twice)
			w.want(t, map[string]int{token: 2}) // no Basic request to the GraphQL endpoint, none to /graphql
			noError(t, op.run(context.Background(), c))
			w.want(t, map[string]int{token: 3, gql: 1})
			if got := w.of(gql)[0].auth(); got != "Bearer at3" {
				t.Errorf("the next call went out with %q", got)
			}
		})
	}
}

// T-6432
func TestAQueryGetsASecondTry(t *testing.T) {
	nilContext := operation{"typed query with a nil context", func(_ context.Context, c *rearm.Client) error {
		return typedQuery.run(nil, c) // genqlient accepts one
	}}
	for _, code := range briefFaults {
		for _, op := range []operation{rawQuery, typedQuery, nilContext} {
			for _, kind := range []string{gql, legacy} {
				bubble(t, fmt.Sprintf("%s %s %d", op.name, kind, code), func(t *testing.T) {
					w := &wire{script: inOrder(map[string][]answer{kind: {status(code)}})}
					var opts []rearm.Option
					if kind == legacy {
						opts = append(opts, rearm.WithLegacyEndpoint())
					}
					noError(t, op.run(context.Background(), setup{name: keyKind}.client(t, w, false, opts...)))
					got := w.of(kind)
					if len(got) != 2 {
						t.Fatalf("%d requests, want 2", len(got))
					}
					sameQuery(t, got[0], got[1])
					if got[1].auth() == "" || got[1].auth() != got[0].auth() || got[1].header.Get("X-XSRF-TOKEN") != got[0].header.Get("X-XSRF-TOKEN") {
						t.Errorf("credentials of the second try %v, of the first %v", got[1].header, got[0].header)
					}
				})
			}
		}
	}
}

// T-6433
func TestAQueryThatFailsTwiceReportsTheLastStatus(t *testing.T) {
	for _, last := range []answer{{status: 502, body: "bad gateway"}, {status: 404, body: "no such page"}} {
		bubble(t, fmt.Sprint(last.status), func(t *testing.T) {
			script := inOrder(map[string][]answer{gql: {status(503), last, status(503), last}})
			w := &wire{script: script}
			c := setup{name: keyKind}.client(t, w, true)

			err := rawQuery.run(context.Background(), c)
			want := fmt.Sprintf("rearm: request failed with status %d%s: %s", last.status, twice, last.body)
			var se *rearm.StatusError
			if !errors.As(err, &se) || se.StatusCode != last.status || err.Error() != want {
				t.Errorf("Raw: %T %v, want %q", err, err, want)
			}

			err = typedQuery.run(context.Background(), c)
			var he *graphql.HTTPError
			if !errors.As(err, &he) || he.StatusCode != last.status || err.Error() != he.Error()+twice {
				t.Errorf("typed: %T %v", err, err)
			}
			w.want(t, map[string]int{gql: 4})
		})
	}
	bubble(t, "JSON body", func(t *testing.T) {
		w := &wire{script: inOrder(map[string][]answer{gql: {status(503), {status: 503, body: `{"message":"Service Unavailable"}`}}})}
		err := rawQuery.run(context.Background(), setup{name: keyKind}.client(t, w, true))
		if want := "rearm: request failed with status 503" + twice; err == nil || err.Error() != want {
			t.Errorf("%v, want %q", err, want)
		}
	})
}

// T-6434, against a real HTTP server that counts what arrives.
func TestAMutationIsSentOnceAfterAFault(t *testing.T) {
	t.Cleanup(rearm.SetSecondTry(5*time.Millisecond, 0))
	for _, code := range briefFaults {
		for _, op := range changes {
			for _, exchangeFault := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s %d exchange fault %v", op.name, code, exchangeFault), func(t *testing.T) {
					var mu sync.Mutex
					tokens, arrived := 0, 0
					srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						mu.Lock()
						defer mu.Unlock()
						if r.URL.Path == rearm.TokenPath {
							if tokens++; exchangeFault && tokens == 1 {
								w.WriteHeader(503)
								return
							}
							_, _ = io.WriteString(w, `{"access_token":"at","expires_in":3600}`)
							return
						}
						arrived++
						for _, h := range []string{"Idempotency-Key", "X-Idempotency-Key"} {
							if _, there := r.Header[h]; there {
								t.Errorf("the request has the header %s", h)
							}
						}
						_, _ = io.Copy(io.Discard, r.Body)
						w.WriteHeader(code)
					}))
					defer srv.Close()
					c, err := rearm.New(srv.URL, "id", "secret")
					if err != nil {
						t.Fatal(err)
					}
					err = op.run(context.Background(), c)
					if err == nil || !strings.Contains(err.Error(), fmt.Sprint(code)) || strings.Contains(err.Error(), "tried twice") {
						t.Errorf("error %v, want the status %d without a note", err, code)
					}
					mu.Lock()
					defer mu.Unlock()
					if arrived != 1 {
						t.Errorf("the server got it %d times, want once", arrived)
					}
					if want := map[bool]int{false: 1, true: 2}[exchangeFault]; tokens != want {
						t.Errorf("%d token requests, want %d", tokens, want)
					}
				})
			}
		}
	}
}

// T-6435
func TestWhatMayBeRepeated(t *testing.T) {
	doc := func(query string) string {
		return fmt.Sprintf(`{"operationName":"Q","query":%q,"variables":{}}`, query)
	}
	const plain = "application/json"
	for _, c := range []struct {
		name, method, contentType, body string
		download, want                  bool
	}{
		{"query", "POST", plain, doc("query Q { a }"), false, true},
		{"charset", "POST", plain + "; charset=utf-8", doc("query Q { a }"), false, true},
		{"short form", "POST", plain, doc("{ a }"), false, true},
		{"leading comment", "POST", plain, doc("\n# mutation M { a }\nquery Q { a }"), false, true},
		{"fragments", "POST", plain, doc("fragment F on A { b } query Q { a { ...F } }"), false, true},
		{"two queries", "POST", plain, doc("query Q { a } query P { b }"), false, true},
		{"query named like a mutation", "POST", plain, doc("query mutationM { a }"), false, true},
		{"download", "GET", "", "", true, true},
		{"mutation", "POST", plain, doc("mutation M { a }"), false, false},
		{"comment that says query", "POST", plain, doc("# query Q { a }\nmutation M { a }"), false, false},
		{"mutation named like a query", "POST", plain, doc("mutation queryQ { a }"), false, false},
		{"query and mutation", "POST", plain, doc("query Q { a } mutation M { b }"), false, false},
		{"mutation and query", "POST", plain, doc("mutation M { b } query Q { a }"), false, false},
		{"subscription", "POST", plain, doc("subscription S { a }"), false, false},
		{"fragments only", "POST", plain, doc("fragment F on A { b }"), false, false},
		{"broken text", "POST", plain, doc("query Q { a "), false, false},
		{"empty text", "POST", plain, doc(""), false, false},
		{"no query member", "POST", plain, `{"operationName":"Q"}`, false, false},
		{"query member in capitals", "POST", plain, `{"query":"mutation M { a }","Query":"query Q { a }"}`, false, false},
		{"query member not a text", "POST", plain, `{"query":["query Q { a }"]}`, false, false},
		{"not JSON", "POST", plain, "query Q { a }", false, false},
		{"multipart", "POST", "multipart/form-data; boundary=x", doc("query Q { a }"), false, false},
		{"form", "POST", "application/x-www-form-urlencoded", doc("query Q { a }"), false, false},
		{"no media type", "POST", "", doc("query Q { a }"), false, false},
		{"PUT", "PUT", plain, doc("query Q { a }"), false, false},
		{"GET of another call", "GET", "", "", false, false},
		{"GET with a body", "GET", plain, doc("mutation M { a }"), true, false},
		{"DELETE of a download", "DELETE", "", "", true, false},
	} {
		req, err := http.NewRequest(c.method, wireURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		if c.contentType != "" {
			req.Header.Set("Content-Type", c.contentType)
		}
		if got := rearm.MayRepeat(req, []byte(c.body), c.download); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// net/http follows a redirected POST with a GET. That one is not the mutation, and the error must not
// say that the mutation was tried twice.
func TestTheRedirectOfAMutationIsNotTriedTwice(t *testing.T) {
	redirect := answer{status: 302, header: http.Header{"Location": {wireURL + "/elsewhere"}}}
	for _, op := range changes {
		bubble(t, op.name, func(t *testing.T) {
			w := &wire{script: inOrder(map[string][]answer{gql: {redirect}, other: {status(503)}})}
			err := op.run(context.Background(), setup{name: keyKind}.client(t, w, true))
			if err == nil || !strings.Contains(err.Error(), "503") || strings.Contains(err.Error(), "tried twice") {
				t.Errorf("error %v, want the status 503 without a note", err)
			}
			w.want(t, map[string]int{gql: 1, other: 1})
			if m := w.of(other)[0].method; m != http.MethodGet {
				t.Errorf("the redirect was followed with a %s", m)
			}
		})
	}
	bubble(t, "download", func(t *testing.T) {
		w := &wire{script: inOrder(map[string][]answer{download: {redirect}, other: {status(503), {status: 200, body: "bytes"}}})}
		r, _, err := rearm.DownloadArtifact(context.Background(), setup{name: keyKind}.client(t, w, true), "a1", true, 0)
		noError(t, err)
		if err == nil {
			if b, _ := io.ReadAll(r); string(b) != "bytes" {
				t.Errorf("read %q", b)
			}
			_ = r.Close()
		}
		w.want(t, map[string]int{download: 1, other: 2})
	})
}

// T-6436
func TestAFaultIsNoVerdictOnTheCredential(t *testing.T) {
	const body = `{"error":"x","error_description":"y"}`
	texts := map[string]string{keyKind: "token exchange", sessionKind: "session refresh", identityKind: "assertion exchange"}
	refusal := func(err error) bool {
		var se *rearm.SessionError
		var ae *rearm.AssertionError
		return errors.As(err, &se) || errors.As(err, &ae)
	}
	for _, code := range []int{503, 429} {
		for kind, words := range texts {
			bubble(t, fmt.Sprintf("%s %d", kind, code), func(t *testing.T) {
				fault := answer{status: code, body: body}
				w := &wire{script: inOrder(map[string][]answer{token: {fault, fault}, gql: {status(401)}})}
				set := rearm.SessionTokens{AccessToken: "held", AccessTokenExpiry: time.Now().Add(time.Hour)}
				store := sessiontest.NewMemoryTokenStore(set)
				var opts []rearm.Option
				if kind == keyKind {
					opts = append(opts, rearm.WithTokenStore(store))
				}
				// the key client holds a token, which the server refuses; the others have none
				c := setup{name: kind}.client(t, w, kind == keyKind, opts...)
				err := rawQuery.run(context.Background(), c)
				want := fmt.Sprintf("rearm: %s failed with status %d", words, code)
				if code == 503 {
					want += twice
				}
				endsWith(t, err, want)
				if refusal(err) {
					t.Errorf("the fault reads as a refused credential: %v", err)
				}
				if got := store.Get(); got.AccessToken != "held" {
					t.Errorf("the store was emptied: %+v", got)
				}
				if got, want := len(w.of(token)), map[int]int{503: 2, 429: 1}[code]; got != want {
					t.Errorf("%d token requests, want %d", got, want)
				}
			})
		}
	}
	for _, kind := range []string{sessionKind, identityKind} {
		bubble(t, kind+" 200", func(t *testing.T) {
			w := &wire{script: func(sent) answer { return answer{status: 200, body: body} }}
			if err := rawQuery.run(context.Background(), setup{name: kind}.client(t, w, false)); !refusal(err) {
				t.Errorf("%v is no refusal", err)
			}
			w.want(t, map[string]int{token: 1})
		})
	}
	bubble(t, "a refused key empties the store", func(t *testing.T) {
		w := &wire{script: inOrder(map[string][]answer{token: {{status: 400, body: body}}, gql: {status(401)}})}
		store := sessiontest.NewMemoryTokenStore(rearm.SessionTokens{AccessToken: "held", AccessTokenExpiry: time.Now().Add(time.Hour)})
		endsWith(t, rawQuery.run(context.Background(), setup{name: keyKind}.client(t, w, true, rearm.WithTokenStore(store))), "rearm: token exchange failed: x: y")
		if got := store.Get(); got.AccessToken != "" {
			t.Errorf("the store still holds %+v", got)
		}
	})
}

// T-6438
func TestAnAssertionExchangeUsesAFreshIdentityToken(t *testing.T) {
	broken := errors.New("no identity today")
	for _, c := range []struct {
		name   string
		second string
		err    error
		want   string
	}{
		{name: "new", second: "jwt2"},
		{name: "same", second: "jwt1", want: "rearm: assertion exchange: rearm: second try after status 503: the identity token source gave the same token again"},
		{name: "error", err: broken, want: "rearm: assertion exchange: rearm: second try after status 503: no identity today"},
	} {
		bubble(t, c.name, func(t *testing.T) {
			w := &wire{script: inOrder(map[string][]answer{token: {status(503)}})}
			asked := 0
			var secondAt time.Time
			client, err := rearm.NewWithAssertion(wireURL, "org1", func(context.Context) (string, error) {
				if asked++; asked == 1 {
					return "jwt1", nil
				}
				secondAt = time.Now()
				return c.second, c.err
			}, rearm.WithHTTPClient(w.hc()))
			if err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			err = rawQuery.run(context.Background(), client)
			if asked != 2 || secondAt.Sub(start) < time.Second {
				t.Errorf("the source was asked %d times, the second time after %s", asked, secondAt.Sub(start))
			}
			if c.want != "" {
				endsWith(t, err, c.want)
				if c.err != nil && !errors.Is(err, c.err) {
					t.Errorf("%v does not wrap the error of the source", err)
				}
				w.want(t, map[string]int{token: 1})
				return
			}
			noError(t, err)
			w.want(t, map[string]int{token: 2, gql: 1})
			for i, r := range w.of(token) {
				if want := fmt.Sprintf("assertion=jwt%d&client_id=org1", i+1); !strings.Contains(r.body, want) {
					t.Errorf("request %d carried %q, want %q", i+1, r.body, want)
				}
			}
		})
	}
}

// T-6439
func TestADevicePollGetsASecondTry(t *testing.T) {
	pending := answer{status: 200, body: `{"error":"authorization_pending"}`}
	fault := answer{status: 503, body: `{"error":"access_denied","error_description":"y"}`}
	for _, c := range []struct {
		name  string
		list  []answer
		want  rearm.DevicePollStatus
		words string
	}{
		{"pending", []answer{status(503), pending}, rearm.DevicePending, ""},
		{"delivered", []answer{status(503), ok}, rearm.DeviceDelivered, ""},
		{"twice", []answer{status(503), status(503)}, rearm.DeviceInvalid, "unexpected response (status 503)" + twice},
		{"twice with an error member", []answer{fault, fault}, rearm.DeviceInvalid, "unexpected response (status 503)" + twice},
	} {
		bubble(t, c.name, func(t *testing.T) {
			w := &wire{script: inOrder(map[string][]answer{token: c.list})}
			got, err := rearm.PollDeviceLogin(context.Background(), w.hc(), wireURL, "code1")
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != c.want || got.Description != c.words {
				t.Errorf("%s %q, want %s %q", got.Status, got.Description, c.want, c.words)
			}
			w.want(t, map[string]int{token: 2})
			for _, r := range w.of(token) {
				if !strings.Contains(r.body, "device_code=code1") {
					t.Errorf("a poll carried %q", r.body)
				}
			}
		})
	}
	bubble(t, "refused at once", func(t *testing.T) {
		w := &wire{script: inOrder(map[string][]answer{token: {{status: 400, body: `{"error":"expired_token"}`}}})}
		if got, err := rearm.PollDeviceLogin(context.Background(), w.hc(), wireURL, "code1"); err != nil || got.Status != rearm.DeviceExpired {
			t.Errorf("%+v %v", got, err)
		}
		w.want(t, map[string]int{token: 1})
	})
	t.Run("nil context", func(t *testing.T) {
		w := &wire{script: good}
		_, err := rearm.PollDeviceLogin(nil, w.hc(), wireURL, "code1") // the error of today
		if err == nil || err.Error() != "net/http: nil Context" {
			t.Errorf("%v", err)
		}
	})
}

// closing records what happens to a body.
type closing struct {
	io.Reader
	closed, readAfterClose bool
	reads                  int
	eof                    bool
}

func (c *closing) Read(p []byte) (int, error) {
	c.reads++
	c.readAfterClose = c.readAfterClose || c.closed
	n, err := c.Reader.Read(p)
	c.eof = c.eof || err == io.EOF
	return n, err
}

func (c *closing) Close() error { c.closed = true; return nil }

// T-6440
func TestADownloadGetsASecondTryBeforeItsBodyStarts(t *testing.T) {
	bubble(t, "status", func(t *testing.T) {
		first := &closing{Reader: strings.NewReader("a page of the proxy")}
		w := &wire{script: inOrder(map[string][]answer{download: {{status: 503, stream: first}}})}
		r, _, err := rearm.DownloadArtifact(context.Background(), setup{name: keyKind}.client(t, w, false), "a1", true, 0)
		if err != nil {
			t.Fatal(err)
		}
		if b, err := io.ReadAll(r); err != nil || string(b) != "the stored bytes" {
			t.Errorf("read %q, %v", b, err)
		}
		_ = r.Close()
		if !first.closed || first.reads != 0 {
			t.Errorf("the first body was closed %v and read %d times, want closed and unread", first.closed, first.reads)
		}
		if n := len(w.of(download)); n != 2 {
			t.Errorf("%d downloads, want 2", n)
		}
	})
	bubble(t, "body breaks", func(t *testing.T) {
		half := &closing{Reader: io.MultiReader(strings.NewReader("half"), errReader{})}
		w := &wire{script: inOrder(map[string][]answer{download: {{status: 200, stream: half, body: "x"}}})}
		r, _, err := rearm.DownloadArtifact(context.Background(), setup{name: keyKind}.client(t, w, false), "a1", true, 0)
		if err != nil {
			t.Fatal(err)
		}
		if b, err := io.ReadAll(r); !errors.Is(err, errWire) || string(b) != "half" {
			t.Errorf("read %q, %v", b, err)
		}
		_ = r.Close()
		if n := len(w.of(download)); n != 1 {
			t.Errorf("%d downloads, want 1", n)
		}
	})
	bubble(t, "twice", func(t *testing.T) {
		w := &wire{script: inOrder(map[string][]answer{download: {status(503), status(504)}})}
		_, _, err := rearm.DownloadArtifact(context.Background(), setup{name: keyKind}.client(t, w, true), "a1", true, 0)
		if want := "rearm: artifact download failed with status 504" + twice; err == nil || err.Error() != want {
			t.Errorf("%v, want %q", err, want)
		}
	})
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errWire }

// T-6441
func TestTheWaitBeforeASecondTry(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	date := func(d time.Duration) string { return now.Add(d).Format(http.TimeFormat) }
	cases := []struct {
		header string
		want   time.Duration // the least wait; 0 is no second try
	}{
		{"", time.Second}, {"0", time.Second}, {"1", time.Second}, {"3", 3 * time.Second}, {" 3 ", 3 * time.Second}, {"5", 5 * time.Second},
		{"6", 0}, {"-1", time.Second}, {"abc", time.Second}, {"1.5", time.Second},
		{"99999999999999999999", 0}, {"-99999999999999999999", time.Second}, {"9223372036854775807", 0},
		{date(3 * time.Second), 3 * time.Second}, {date(5 * time.Second), 5 * time.Second}, {date(6 * time.Second), 0},
		{date(-time.Hour), time.Second}, {date(0), time.Second}, {date(time.Hour), 0},
	}
	for _, jitter := range []time.Duration{0, time.Second} {
		restore := rearm.SetSecondTry(time.Second, jitter)
		for _, c := range cases {
			for range 50 {
				got, again := rearm.WaitBeforeSecondTry(c.header, now)
				if again != (c.want != 0) || got < c.want || got > c.want+jitter {
					t.Errorf("Retry-After %q, random part %s: %s %v, want %s", c.header, jitter, got, again, c.want)
					break
				}
			}
		}
		restore()
	}
	after := func(code int, v string) answer { return answer{status: code, header: http.Header{"Retry-After": {v}}} }
	const longer = " (not retried: the server asked for a longer wait)"
	bubble(t, "6 is not waited for", func(t *testing.T) {
		w := &wire{script: inOrder(map[string][]answer{token: {after(503, "6"), ok}, gql: {after(503, "6"), after(503, "6")}})}
		c := setup{name: keyKind}.client(t, w, false)
		start := time.Now()
		endsWith(t, rawQuery.run(context.Background(), c), "rearm: token exchange failed with status 503"+longer)
		w.want(t, map[string]int{token: 1})
		endsWith(t, rawQuery.run(context.Background(), c), "rearm: request failed with status 503"+longer+": ")
		endsWith(t, typedQuery.run(context.Background(), c), longer)
		w.want(t, map[string]int{token: 2, gql: 2})
		if d := time.Since(start); d != 0 {
			t.Errorf("the calls took %s", d)
		}
	})
	bubble(t, "3 is waited for", func(t *testing.T) {
		w := &wire{script: inOrder(map[string][]answer{gql: {after(503, "3")}})}
		start := time.Now()
		noError(t, rawQuery.run(context.Background(), setup{name: keyKind}.client(t, w, true)))
		if d := time.Since(start); d < 3*time.Second || d >= 4*time.Second {
			t.Errorf("the second try came after %s", d)
		}
	})
}

// T-6442
func TestTheContextEndsTheWait(t *testing.T) {
	for _, kind := range []string{token, gql} {
		bubble(t, "cancelled "+kind, func(t *testing.T) {
			body := &closing{Reader: strings.NewReader("")}
			w := &wire{script: inOrder(map[string][]answer{kind: {{status: 503, stream: body}}})}
			ctx, cancel := context.WithCancel(context.Background())
			time.AfterFunc(100*time.Millisecond, cancel)
			start := time.Now()
			err := rawQuery.run(ctx, setup{name: keyKind}.client(t, w, kind == gql))
			if !errors.Is(err, context.Canceled) || !strings.HasSuffix(err.Error(), "rearm: waiting for a second try after status 503: context canceled") {
				t.Errorf("error %v", err)
			}
			if d := time.Since(start); d != 100*time.Millisecond {
				t.Errorf("it returned after %s", d)
			}
			w.want(t, map[string]int{kind: 1})
			if !body.closed {
				t.Error("the first body was left open")
			}
		})
		bubble(t, "near deadline "+kind, func(t *testing.T) {
			w := &wire{script: inOrder(map[string][]answer{kind: {status(503)}})}
			ctx, cancel := context.WithTimeout(context.Background(), 900*time.Millisecond)
			defer cancel()
			start := time.Now()
			endsWith(t, rawQuery.run(ctx, setup{name: keyKind}.client(t, w, kind == gql)),
				map[string]string{token: "rearm: token exchange failed with status 503", gql: "rearm: request failed with status 503: "}[kind])
			if d := time.Since(start); d != 0 {
				t.Errorf("it returned after %s", d)
			}
			w.want(t, map[string]int{kind: 1})
		})
	}
}

// T-6443
func TestTheLongestPathOfAQuery(t *testing.T) {
	f, u := status(503), status(401)
	for _, c := range []struct {
		name  string
		setup setup
		lists map[string][]answer
		total int
		want  string
	}{
		{"key, second try at the start", setup{name: keyKind}, map[string][]answer{token: {f, ok, ok, f}, gql: {u, f, f, f}}, 5, "status 503: "},
		{"key, second try at the renewal", setup{name: keyKind}, map[string][]answer{token: {ok, f, ok, f}, gql: {u, f, f, f}}, 5, "status 503: "},
		{"key, second try at the end", setup{name: keyKind}, map[string][]answer{token: {ok, ok, f}, gql: {u, f, f, f}}, 5, "status 503" + twice + ": "},
		{"session, second try at the start", setup{name: sessionKind}, map[string][]answer{token: {f, ok, ok, f}, gql: {u, f, f, f}}, 5, "status 503: "},
		{"session, second try at the end", setup{name: sessionKind}, map[string][]answer{token: {ok, ok, f}, gql: {u, f, f, f}}, 5, "status 503" + twice + ": "},
		{"identity token", setup{name: identityKind}, map[string][]answer{token: {f, ok, f}, gql: {f, f, f}}, 3, "status 503: "},
		{"old server", setup{name: keyKind}, map[string][]answer{token: {f, status(404)}, gql: {status(404)}, legacy: {status(403), f, f}}, 7, "status 503: "},
	} {
		bubble(t, c.name, func(t *testing.T) {
			w := &wire{script: inOrder(c.lists)}
			endsWith(t, rawQuery.run(context.Background(), c.setup.client(t, w, false)), "rearm: request failed with "+c.want)
			if w.total() != c.total {
				t.Errorf("%d requests, want %d", w.total(), c.total)
			}
		})
	}
}

// T-6444
func TestAFaultDoesNotChangeTheFallback(t *testing.T) {
	bubble(t, "old server", func(t *testing.T) {
		w := &wire{script: inOrder(map[string][]answer{token: {status(503), status(404)}, gql: {status(404)}})}
		noError(t, rawQuery.run(context.Background(), setup{name: keyKind}.client(t, w, false)))
		w.want(t, map[string]int{token: 2, gql: 1, csrf: 1, legacy: 1})
	})
	bubble(t, "Basic", func(t *testing.T) {
		w := &wire{script: inOrder(map[string][]answer{gql: {status(503), status(503)}})}
		endsWith(t, rawQuery.run(context.Background(), setup{name: keyKind}.client(t, w, false, rearm.WithoutTokenExchange())), "rearm: request failed with status 503"+twice+": ")
		w.want(t, map[string]int{gql: 2})
	})
}

// T-6447
func TestWithoutRetrySendsOnce(t *testing.T) {
	texts := map[string]string{keyKind: "token exchange", sessionKind: "session refresh", identityKind: "assertion exchange"}
	for kind, words := range texts {
		bubble(t, kind, func(t *testing.T) {
			f := status(503)
			w := &wire{script: func(sent) answer { return f }}
			start := time.Now()
			c := setup{name: kind}.client(t, w, false, rearm.WithoutRetry())
			endsWith(t, rawQuery.run(context.Background(), c), "rearm: "+words+" failed with status 503")
			w.want(t, map[string]int{token: 1})

			c = setup{name: kind}.client(t, w, true, rearm.WithoutRetry())
			endsWith(t, rawQuery.run(context.Background(), c), "rearm: request failed with status 503: ")
			var he *graphql.HTTPError
			if err := typedQuery.run(context.Background(), c); !errors.As(err, &he) || err.Error() != he.Error() {
				t.Errorf("typed: %v", err)
			}
			w.want(t, map[string]int{token: 1, gql: 2})
			_, _, err := rearm.DownloadArtifact(context.Background(), c, "a1", false, 2)
			endsWith(t, err, "rearm: artifact download failed with status 503")
			w.want(t, map[string]int{token: 1, gql: 2, download: 1})
			if d := time.Since(start); d != 0 {
				t.Errorf("the calls took %s", d)
			}
		})
	}
}

// T-6448
func TestARateLimitIsNotTriedAgain(t *testing.T) {
	limit := answer{status: 429, body: `{"error":"Rate limit exceeded"}`, header: http.Header{"Retry-After": {"1"}}}
	for _, kind := range []string{token, gql} {
		bubble(t, kind, func(t *testing.T) {
			w := &wire{script: inOrder(map[string][]answer{kind: {limit, limit}})}
			endsWith(t, rawQuery.run(context.Background(), setup{name: keyKind}.client(t, w, kind == gql)), "failed with status 429")
			w.want(t, map[string]int{kind: 1})
		})
	}
	bubble(t, "after a fault", func(t *testing.T) {
		w := &wire{script: inOrder(map[string][]answer{token: {status(503), limit}})}
		endsWith(t, rawQuery.run(context.Background(), setup{name: keyKind}.client(t, w, false)), "rearm: token exchange failed with status 429"+twice)
		w.want(t, map[string]int{token: 2})
	})
}

// T-6449
func TestAFailedConnectionIsNotTriedAgain(t *testing.T) {
	broken := answer{err: errWire}
	for _, c := range []struct {
		kind, first, second string
	}{
		{token, ": rearm: token exchange: the wire broke", ": rearm: token exchange: rearm: second try after status 503: the wire broke"},
		{gql, ": the wire broke", ": rearm: second try after status 503: the wire broke"},
	} {
		bubble(t, "at once "+c.kind, func(t *testing.T) {
			w := &wire{script: inOrder(map[string][]answer{c.kind: {broken}})}
			err := rawQuery.run(context.Background(), setup{name: keyKind}.client(t, w, c.kind == gql))
			endsWith(t, err, c.first)
			if !errors.Is(err, errWire) || strings.Contains(err.Error(), "second try") {
				t.Errorf("error %v", err)
			}
			w.want(t, map[string]int{c.kind: 1})
		})
		bubble(t, "after a fault "+c.kind, func(t *testing.T) {
			w := &wire{script: inOrder(map[string][]answer{c.kind: {status(503), broken}})}
			err := rawQuery.run(context.Background(), setup{name: keyKind}.client(t, w, c.kind == gql))
			endsWith(t, err, c.second)
			if !errors.Is(err, errWire) {
				t.Errorf("%v does not wrap the error of the transport", err)
			}
			w.want(t, map[string]int{c.kind: 2})
		})
	}
}
