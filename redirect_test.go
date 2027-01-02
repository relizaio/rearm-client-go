package rearm_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	rearm "github.com/relizaio/rearm-client-go"
	"github.com/relizaio/rearm-client-go/sessiontest"
)

// Redirects are followed within one origin (scheme, host and port), and from http to https on the same
// host with default ports. Redirects to another origin are refused, and the error names both origins.

const (
	home      = "https://rearm.example.com"
	plainHome = "http://rearm.example.com"
	elsewhere = "https://other.example.net"
)

var (
	everyRedirect  = []int{301, 302, 303, 307, 308}
	sameMethodOnly = []int{307, 308}
	fetch          = operation{"download", func(ctx context.Context, c *rearm.Client) error {
		r, _, err := rearm.DownloadArtifact(ctx, c, "a1", true, 3)
		if err == nil {
			_ = r.Close()
		}
		return err
	}}
	everyCall = []operation{rawQuery, typedQuery, rawChange, typedChange, upload, fetch}
)

// visit is one request that arrived.
type visit struct {
	origin, method, path string
	header               http.Header
	body                 string
}

func (v visit) String() string { return v.method + " " + v.origin + v.path }

// hosts is a network of servers: a transport that knows which origin a request went to.
type hosts struct {
	answer func(v visit) answer

	mu     sync.Mutex
	visits []visit
}

func (h *hosts) RoundTrip(req *http.Request) (*http.Response, error) {
	v := visit{origin: req.URL.Scheme + "://" + req.URL.Host, method: req.Method, path: req.URL.Path, header: req.Header.Clone()}
	if req.Body != nil {
		b, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		_ = req.Body.Close()
		v.body = string(b)
	}
	h.mu.Lock()
	h.visits = append(h.visits, v)
	a := h.answer(v)
	h.mu.Unlock()
	if a.header == nil {
		a.header = http.Header{}
	}
	return &http.Response{StatusCode: a.status, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, Header: a.header, Request: req,
		Body: io.NopCloser(strings.NewReader(a.body)), ContentLength: -1}, nil
}

func (h *hosts) hc() *http.Client { return &http.Client{Transport: h, Timeout: 60 * time.Second} }

func (h *hosts) seen() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for _, v := range h.visits {
		out = append(out, v.String())
	}
	return out
}

func (h *hosts) want(t *testing.T, visits ...string) {
	t.Helper()
	if got := h.seen(); !slices.Equal(got, visits) {
		t.Errorf("requests\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(visits, "\n  "))
	}
}

// ready is the good answer of a server.
func ready(v visit) answer {
	s := sent{kind: other, n: 1}
	switch {
	case v.path == rearm.TokenPath:
		s.kind = token
	case v.path == rearm.DeviceCodePath:
		return answer{status: 200, body: `{"device_code":"d1","user_code":"u1","interval":1}`}
	case strings.HasSuffix(v.path, "/fetchCsrf"):
		s.kind = csrf
	case strings.Contains(v.path, "/artifact/"):
		s.kind = download
	}
	return good(s)
}

func redirect(status int, location string) answer {
	return answer{status: status, header: http.Header{"Location": {location}}}
}

// isCall says whether a request is the call itself, not the token or the CSRF request before it.
func isCall(path string) bool {
	return path != rearm.TokenPath && !strings.HasSuffix(path, "/fetchCsrf")
}

// notFollowed checks the error of a redirect that was not followed: its type and its whole text.
func notFollowed(t *testing.T, err error, origin, target string) {
	t.Helper()
	var re *rearm.RedirectError
	want := fmt.Sprintf("rearm: %s redirects to %s, and this redirect is not followed; check the configured ReARM address", origin, target)
	if !errors.As(err, &re) || re.Origin != origin || re.Target != target || err.Error() != want {
		t.Errorf("%T %v\nwant %q", err, err, want)
	}
}

// clientKinds are the kinds of client, each with a way to build it.
var clientKinds = []struct {
	name    string
	build   func(address string, opts ...rearm.Option) (*rearm.Client, error)
	first   string // the request before the first call, "" for none
	graphQL string
}{
	{"key", func(a string, opts ...rearm.Option) (*rearm.Client, error) {
		return rearm.New(a, "id", "secret", opts...)
	}, "POST /api/programmatic/token", rearm.ProgrammaticPath},
	{"key without the exchange", func(a string, opts ...rearm.Option) (*rearm.Client, error) {
		return rearm.New(a, "id", "secret", append(opts, rearm.WithoutTokenExchange())...)
	}, "", rearm.ProgrammaticPath},
	{"session", func(a string, opts ...rearm.Option) (*rearm.Client, error) {
		return rearm.NewWithSession(a, "rt0", rearm.SessionTokens{AccessToken: "held", AccessTokenExpiry: time.Now().Add(time.Hour)}, nil, opts...)
	}, "", rearm.ProgrammaticPath},
	{"identity", func(a string, opts ...rearm.Option) (*rearm.Client, error) {
		return rearm.NewWithAssertion(a, "", func(context.Context) (string, error) { return "jwt1", nil }, opts...)
	}, "POST /api/programmatic/token", rearm.ProgrammaticPath},
	{"legacy endpoint", func(a string, opts ...rearm.Option) (*rearm.Client, error) {
		return rearm.New(a, "id", "secret", append(opts, rearm.WithLegacyEndpoint())...)
	}, "GET /api/manual/v1/fetchCsrf", rearm.LegacyPath},
}

func TestRedirectsToAnotherOriginAreRefused(t *testing.T) {
	const origin = "https://rearm.example.com:8443"
	for _, target := range []struct{ name, origin string }{
		{"another host", "https://other.example.net:8443"},
		{"a subdomain", "https://a.rearm.example.com:8443"},
		{"another port", "https://rearm.example.com"},
		{"http", "http://rearm.example.com:8443"},
	} {
		for _, path := range []string{rearm.ProgrammaticPath, rearm.LegacyPath, "/x"} {
			for _, kind := range clientKinds {
				for _, op := range everyCall {
					for _, code := range everyRedirect {
						h := &hosts{answer: func(v visit) answer {
							if v.origin == origin && isCall(v.path) {
								return redirect(code, target.origin+path+"?a=b")
							}
							return ready(v)
						}}
						c, err := kind.build(origin, rearm.WithHTTPClient(h.hc()))
						if err != nil {
							t.Fatal(err)
						}
						t.Run(fmt.Sprintf("%s%s %s %s %d", target.name, path, kind.name, op.name, code), func(t *testing.T) {
							notFollowed(t, op.run(context.Background(), c), origin, target.origin)
							seen := h.seen()
							want := 1
							if kind.first != "" {
								want = 2
							}
							if len(seen) != want {
								t.Errorf("requests %q, want %d", seen, want)
							}
							for _, s := range seen {
								if !strings.Contains(s, " "+origin+"/") {
									t.Errorf("a request went to %s", s)
								}
							}
						})
					}
				}
			}
		}
	}
}

func TestARedirectWithinTheOriginIsFollowed(t *testing.T) {
	for _, location := range []string{"/moved", "https://rearm.example.com:443/moved", "https://REARM.example.com/moved"} {
		for _, kind := range clientKinds {
			for _, op := range everyCall {
				for _, code := range sameMethodOnly {
					t.Run(fmt.Sprintf("%s %s %s %d", location, kind.name, op.name, code), func(t *testing.T) {
						h := &hosts{answer: func(v visit) answer {
							switch {
							case v.path == "/moved" && op.name == fetch.name:
								return answer{status: 200, body: "the stored bytes"}
							case isCall(v.path) && v.path != "/moved":
								return redirect(code, location)
							}
							return ready(v)
						}}
						c, err := kind.build(home+"/", rearm.WithHTTPClient(h.hc()))
						if err != nil {
							t.Fatal(err)
						}
						noError(t, op.run(context.Background(), c))
						h.mu.Lock()
						defer h.mu.Unlock()
						n := len(h.visits)
						from, to := h.visits[n-2], h.visits[n-1]
						if to.path != "/moved" || to.method != from.method || to.body != from.body || to.header.Get("Authorization") == "" {
							t.Errorf("%s was followed by %s", from, to)
						}
					})
				}
			}
		}
	}
}

func TestTheStepFromHTTPToHTTPS(t *testing.T) {
	run := func(t *testing.T, address, location string, code int, op operation) (*hosts, error) {
		h := &hosts{answer: func(v visit) answer {
			if v.origin+"/" == strings.TrimSuffix(address, "/")+"/" {
				return redirect(code, location+v.path)
			}
			return ready(v)
		}}
		c, err := rearm.New(address, "id", "secret", rearm.WithHTTPClient(h.hc()), rearm.WithoutTokenExchange())
		if err != nil {
			t.Fatal(err)
		}
		return h, op.run(context.Background(), c)
	}
	const artifact = "/api/programmatic/v1/artifact/a1/rawdownload"
	for _, address := range []string{plainHome, plainHome + ":80"} {
		for _, to := range []string{home, home + ":443"} {
			for _, code := range sameMethodOnly {
				h, err := run(t, address, to, code, rawChange)
				noError(t, err)
				h.want(t, "POST "+address+rearm.ProgrammaticPath, "POST "+to+rearm.ProgrammaticPath)
			}
			for _, code := range everyRedirect {
				h, err := run(t, address, to, code, fetch)
				noError(t, err)
				h.want(t, "GET "+address+artifact, "GET "+to+artifact)
			}
		}
	}
	for _, c := range []struct{ address, to string }{
		{plainHome + ":8080", home},
		{plainHome + ":8080", home + ":8443"},
		{plainHome, home + ":8443"},
		{plainHome, elsewhere},
	} {
		for _, op := range []operation{rawChange, fetch} {
			h, err := run(t, c.address, c.to, 307, op)
			notFollowed(t, err, c.address, c.to)
			if got := h.seen(); len(got) != 1 {
				t.Errorf("%s to %s: requests %q, want one", c.address, c.to, got)
			}
		}
	}
}

func TestEveryStepOfAChainIsChecked(t *testing.T) {
	for _, kind := range clientKinds {
		// where each path leads, whatever the origin; the requests after the one that kind makes first
		run := func(t *testing.T, address string, steps map[string]string) ([]string, error) {
			h := &hosts{answer: func(v visit) answer {
				if to, ok := steps[v.origin+v.path]; ok {
					return redirect(307, to)
				}
				return ready(v)
			}}
			c, err := kind.build(address, rearm.WithHTTPClient(h.hc()))
			if err != nil {
				t.Fatal(err)
			}
			err = rawChange.run(context.Background(), c)
			seen := h.seen()
			if kind.first != "" {
				method, path, _ := strings.Cut(kind.first, " ")
				if len(seen) == 0 || seen[0] != method+" "+address+path {
					t.Fatalf("requests %q, want %s first", seen, kind.first)
				}
				seen = seen[1:]
			}
			return seen, err
		}
		gql := kind.graphQL
		for _, c := range []struct {
			name, address  string
			steps          map[string]string
			origin, target string
		}{
			{"to another host", home, map[string]string{home + gql: "/2", home + "/2": elsewhere + "/3"}, home, elsewhere},
			{"to https, to another host", plainHome, map[string]string{plainHome + gql: home + "/2", home + "/2": elsewhere + "/3"}, home, elsewhere},
			{"to https and back", plainHome, map[string]string{plainHome + gql: home + "/2", home + "/2": plainHome + "/3"}, home, plainHome},
		} {
			t.Run(kind.name+" "+c.name, func(t *testing.T) {
				seen, err := run(t, c.address, c.steps)
				notFollowed(t, err, c.origin, c.target)
				if want := []string{"POST " + c.address + gql, "POST " + home + "/2"}; !slices.Equal(seen, want) {
					t.Errorf("requests %q, want %q", seen, want)
				}
			})
		}
		t.Run(kind.name+" a loop", func(t *testing.T) {
			seen, err := run(t, home, map[string]string{home + gql: "/2", home + "/2": "/2"})
			if err == nil || !strings.HasSuffix(err.Error(), "stopped after 10 redirects") {
				t.Errorf("%v", err)
			}
			if len(seen) != 10 {
				t.Errorf("%d requests, want 10", len(seen))
			}
		})
	}
}

func TestTheRequestsBeforeACallFollowNoRedirect(t *testing.T) {
	for _, address := range []struct{ of, to string }{{home, elsewhere}, {plainHome, home}} {
		for _, code := range everyRedirect {
			// every request is redirected until away is set to false; the body reads as a refusal
			away := true
			servers := func() *hosts {
				away = true
				return &hosts{answer: func(v visit) answer {
					if away {
						a := redirect(code, address.to+v.path)
						a.body = `{"error":"invalid_grant"}`
						return a
					}
					return ready(v)
				}}
			}
			name := fmt.Sprintf("%s %d", address.of, code)
			tokenRequest := "POST " + address.of + rearm.TokenPath
			call := "POST " + address.of + rearm.ProgrammaticPath
			for _, kind := range clientKinds {
				if kind.first == "" {
					continue
				}
				t.Run(name+" "+kind.name, func(t *testing.T) {
					h := servers()
					c, err := kind.build(address.of, rearm.WithHTTPClient(h.hc()))
					if err != nil {
						t.Fatal(err)
					}
					notFollowed(t, rawChange.run(context.Background(), c), address.of, address.to)
					method, path, _ := strings.Cut(kind.first, " ")
					first := method + " " + address.of + path
					h.want(t, first)
					// nothing is concluded from it: the next call asks again
					away = false
					noError(t, rawChange.run(context.Background(), c))
					h.want(t, first, first, "POST "+address.of+kind.graphQL)
				})
			}
			t.Run(name+" key with a store", func(t *testing.T) {
				h := servers()
				held := rearm.SessionTokens{AccessToken: "held", AccessTokenExpiry: time.Now().Add(time.Hour)}
				store := sessiontest.NewMemoryTokenStore(held)
				c, err := rearm.New(address.of, "id", "secret", rearm.WithHTTPClient(h.hc()), rearm.WithTokenStore(store))
				if err != nil {
					t.Fatal(err)
				}
				redirected := h.answer
				h.answer = func(v visit) answer {
					if v.header.Get("Authorization") == "Bearer held" {
						return status(401)
					}
					return redirected(v)
				}
				notFollowed(t, rawQuery.run(context.Background(), c), address.of, address.to)
				h.want(t, call, tokenRequest)
				if set, err := store.Load(); err != nil || set.AccessToken != "held" {
					t.Errorf("the store holds %q, %v", set.AccessToken, err)
				}
			})
			t.Run(name+" session", func(t *testing.T) {
				h := servers()
				store := sessiontest.NewMemoryStore(rearm.SessionTokens{RefreshToken: "rt0"})
				c, err := rearm.NewWithSession(address.of, "rt0", rearm.SessionTokens{}, nil, rearm.WithHTTPClient(h.hc()), rearm.WithSessionStore(store))
				if err != nil {
					t.Fatal(err)
				}
				err = rawQuery.run(context.Background(), c)
				notFollowed(t, err, address.of, address.to)
				var se *rearm.SessionError
				if errors.As(err, &se) {
					t.Error("the redirect reads as the end of the session")
				}
				if set, err := store.Load(); err != nil || set.RefreshToken != "rt0" {
					t.Errorf("the store holds %q, %v", set.RefreshToken, err)
				}
				revoke := "POST " + address.of + rearm.RevokePath
				notFollowed(t, c.Revoke(context.Background()), address.of, address.to)
				h.want(t, tokenRequest, revoke)
				away = false
				noError(t, rawQuery.run(context.Background(), c))
				h.want(t, tokenRequest, revoke, tokenRequest, call)
			})
		}
	}
	// a renewal after the step to https starts at the configured address, and follows no redirect either
	for _, kind := range clientKinds {
		if kind.first != "" {
			continue
		}
		t.Run("after the step to https "+kind.name, func(t *testing.T) {
			h := &hosts{answer: func(v visit) answer {
				if v.origin == plainHome {
					return redirect(307, home+v.path)
				}
				return status(401)
			}}
			c, err := kind.build(plainHome, rearm.WithHTTPClient(h.hc()))
			if err != nil {
				t.Fatal(err)
			}
			notFollowed(t, rawQuery.run(context.Background(), c), plainHome, home)
			next := map[string]string{"session": "POST " + plainHome + rearm.TokenPath, "key without the exchange": "GET " + plainHome + "/api/manual/v1/fetchCsrf"}[kind.name]
			h.want(t, "POST "+plainHome+kind.graphQL, "POST "+home+kind.graphQL, next)
		})
	}
	// within the origin the text is the one of any other status
	h := &hosts{answer: func(v visit) answer { return redirect(308, "/x") }}
	c, err := rearm.New(home, "id", "secret", rearm.WithHTTPClient(h.hc()))
	if err != nil {
		t.Fatal(err)
	}
	endsWith(t, rawQuery.run(context.Background(), c), "rearm: token exchange failed with status 308")
	h.want(t, "POST "+home+rearm.TokenPath)
}

func TestDeviceLoginRedirects(t *testing.T) {
	start := func(hc *http.Client, address string) error {
		_, err := rearm.StartDeviceLogin(context.Background(), hc, address, "my-host")
		return err
	}
	poll := func(hc *http.Client, address string) error {
		l, err := rearm.PollDeviceLogin(context.Background(), hc, address, "d1")
		if err == nil && l.Status != rearm.DeviceDelivered {
			err = fmt.Errorf("status %s: %s", l.Status, l.Description)
		}
		return err
	}
	for name, call := range map[string]func(*http.Client, string) error{rearm.DeviceCodePath: start, rearm.TokenPath: poll} {
		for _, code := range everyRedirect {
			h := &hosts{answer: func(v visit) answer {
				if v.origin == home {
					return redirect(code, elsewhere+v.path)
				}
				return ready(v)
			}}
			hc := h.hc()
			asked := 0
			hc.CheckRedirect = func(*http.Request, []*http.Request) error { asked++; return nil }
			notFollowed(t, call(hc, home), home, elsewhere)
			h.want(t, "POST "+home+name)
			if asked != 0 {
				t.Error("the caller's CheckRedirect was asked about a refused redirect")
			}
		}
		for _, code := range sameMethodOnly {
			h := &hosts{answer: func(v visit) answer {
				if v.origin == plainHome {
					return redirect(code, home+v.path)
				}
				return ready(v)
			}}
			noError(t, call(h.hc(), plainHome))
			h.want(t, "POST "+plainHome+name, "POST "+home+name)

			// the caller's own CheckRedirect still has its say
			h.visits = nil
			hc := h.hc()
			mine := errors.New("no redirects here")
			hc.CheckRedirect = func(*http.Request, []*http.Request) error { return mine }
			if err := call(hc, plainHome); !errors.Is(err, mine) {
				t.Errorf("%v, want the error of the caller's CheckRedirect", err)
			}
			if err := hc.CheckRedirect(nil, nil); err != mine {
				t.Error("the caller's http.Client was changed")
			}
			h.want(t, "POST "+plainHome+name)
		}
	}
}

func TestARefusedRedirectIsNotTriedAgain(t *testing.T) {
	bubble(t, "after a brief fault", func(t *testing.T) {
		h := &hosts{answer: ready}
		n := 0
		h.answer = func(v visit) answer {
			if !isCall(v.path) {
				return ready(v)
			}
			if n++; n == 1 {
				return status(503)
			}
			return redirect(307, elsewhere+v.path)
		}
		c, err := rearm.New(home, "id", "secret", rearm.WithHTTPClient(h.hc()))
		if err != nil {
			t.Fatal(err)
		}
		notFollowed(t, rawQuery.run(context.Background(), c), home, elsewhere)
		h.want(t, "POST "+home+rearm.TokenPath, "POST "+home+rearm.ProgrammaticPath, "POST "+home+rearm.ProgrammaticPath)
	})
	bubble(t, "after a renewal", func(t *testing.T) {
		n := 0
		h := &hosts{answer: func(v visit) answer {
			if !isCall(v.path) {
				return ready(v)
			}
			if n++; n == 1 {
				return status(401)
			}
			return redirect(307, elsewhere+v.path)
		}}
		c, err := rearm.New(home, "id", "secret", rearm.WithHTTPClient(h.hc()))
		if err != nil {
			t.Fatal(err)
		}
		notFollowed(t, rawQuery.run(context.Background(), c), home, elsewhere)
		h.want(t, "POST "+home+rearm.TokenPath, "POST "+home+rearm.ProgrammaticPath, "POST "+home+rearm.TokenPath, "POST "+home+rearm.ProgrammaticPath)
	})
	bubble(t, "a token request after a brief fault", func(t *testing.T) {
		n := 0
		h := &hosts{answer: func(v visit) answer {
			if n++; n == 1 {
				return status(503)
			}
			return redirect(307, elsewhere+v.path)
		}}
		c, err := rearm.New(home, "id", "secret", rearm.WithHTTPClient(h.hc()))
		if err != nil {
			t.Fatal(err)
		}
		notFollowed(t, rawQuery.run(context.Background(), c), home, elsewhere)
		h.want(t, "POST "+home+rearm.TokenPath, "POST "+home+rearm.TokenPath)
	})
}

func TestTheErrorNamesOnlyTheOrigins(t *testing.T) {
	for _, c := range []struct{ location, target string }{
		{"https://user:word@other.example.net:8443/the/path?ticket=t1#part", "https://other.example.net:8443"},
		{"//other.example.net/the/path?ticket=t1", elsewhere},
		{"https://other\u202e.example.net/the/path", "https://other%E2%80%AE.example.net"},
		{"ftp://rearm.example.com/the/path?ticket=t1", "ftp://rearm.example.com"},
	} {
		for _, op := range everyCall {
			h := &hosts{answer: func(v visit) answer { return redirect(302, c.location) }}
			client, err := rearm.New(home, "id", "secret", rearm.WithHTTPClient(h.hc()), rearm.WithoutTokenExchange())
			if err != nil {
				t.Fatal(err)
			}
			notFollowed(t, op.run(context.Background(), client), home, c.target)
			client, err = rearm.New(home, "id", "secret", rearm.WithHTTPClient(h.hc()))
			if err != nil {
				t.Fatal(err)
			}
			notFollowed(t, op.run(context.Background(), client), home, c.target)
		}
		h := &hosts{answer: func(v visit) answer { return redirect(302, c.location) }}
		_, err := rearm.StartDeviceLogin(context.Background(), h.hc(), home, "my-host")
		notFollowed(t, err, home, c.target)
		_, err = rearm.PollDeviceLogin(context.Background(), h.hc(), home, "d1")
		notFollowed(t, err, home, c.target)
	}
	// userinfo of the configured address is not repeated either
	h := &hosts{answer: func(v visit) answer { return redirect(302, elsewhere) }}
	client, err := rearm.New("https://user:word@rearm.example.com", "id", "secret", rearm.WithHTTPClient(h.hc()))
	if err != nil {
		t.Fatal(err)
	}
	notFollowed(t, rawQuery.run(context.Background(), client), home, elsewhere)
}

func TestALocationThatCannotBeReadIsNotRepeated(t *testing.T) {
	const location = "https://other.example.net:port/the/path?ticket=t1"
	for _, code := range everyRedirect {
		text := fmt.Sprintf("rearm: %s answered with status %d and a Location that cannot be read", home, code)
		check := func(h *hosts, err error, text string, requests int) {
			t.Helper()
			if err == nil || !strings.HasSuffix(err.Error(), text) || strings.Contains(err.Error(), "ticket") {
				t.Errorf("%d: %v, want %q", code, err, text)
			}
			if seen := h.seen(); len(seen) != requests {
				t.Errorf("%d: requests %q, want %d", code, seen, requests)
			}
		}
		for _, kind := range clientKinds {
			for _, op := range everyCall {
				h := &hosts{answer: func(v visit) answer {
					if isCall(v.path) {
						return redirect(code, location)
					}
					return ready(v)
				}}
				c, err := kind.build(home, rearm.WithHTTPClient(h.hc()))
				if err != nil {
					t.Fatal(err)
				}
				requests := 1
				if kind.first != "" {
					requests = 2
				}
				check(h, op.run(context.Background(), c), text, requests)
			}
		}
		// the requests that follow no redirect keep the text of any other status
		h := &hosts{answer: func(v visit) answer { return redirect(code, location) }}
		c, err := rearm.New(home, "id", "secret", rearm.WithHTTPClient(h.hc()))
		if err != nil {
			t.Fatal(err)
		}
		check(h, rawQuery.run(context.Background(), c), fmt.Sprintf("rearm: token exchange failed with status %d", code), 1)

		h = &hosts{answer: h.answer}
		_, err = rearm.StartDeviceLogin(context.Background(), h.hc(), home, "my-host")
		check(h, err, text, 1)
		h = &hosts{answer: h.answer}
		_, err = rearm.PollDeviceLogin(context.Background(), h.hc(), home, "d1")
		check(h, err, text, 1)
	}
}

func TestTheTransportTakesOnlyItsOwnOrigin(t *testing.T) {
	for _, kind := range clientKinds {
		h := &hosts{answer: ready}
		c, err := kind.build(home, rearm.WithHTTPClient(h.hc()))
		if err != nil {
			t.Fatal(err)
		}
		body := &closing{Reader: strings.NewReader("{}")}
		req, err := http.NewRequest("POST", elsewhere+rearm.ProgrammaticPath, body)
		if err != nil {
			t.Fatal(err)
		}
		_, err = rearm.TransportOf(c).RoundTrip(req)
		notFollowed(t, err, home, elsewhere)
		h.want(t)
		if !body.closed {
			t.Errorf("%s: the body was left open", kind.name)
		}
	}
}

func TestTheCallersClientDoesNotChangeTheRule(t *testing.T) {
	h := &hosts{answer: func(v visit) answer {
		if isCall(v.path) {
			return redirect(307, map[string]string{home: elsewhere, elsewhere: home}[v.origin]+v.path)
		}
		return ready(v)
	}}
	for _, answer := range []error{nil, http.ErrUseLastResponse} {
		hc := h.hc()
		hc.CheckRedirect = func(*http.Request, []*http.Request) error { return answer }
		for _, kind := range clientKinds {
			// two clients on one transport, each redirected to the other's address
			one, err := kind.build(home, rearm.WithHTTPClient(hc))
			if err != nil {
				t.Fatal(err)
			}
			two, err := kind.build(elsewhere, rearm.WithHTTPClient(hc))
			if err != nil {
				t.Fatal(err)
			}
			notFollowed(t, rawChange.run(context.Background(), one), home, elsewhere)
			notFollowed(t, rawChange.run(context.Background(), two), elsewhere, home)
		}
	}
}

func TestWhatIsOneOrigin(t *testing.T) {
	for _, c := range []struct {
		from, to string
		allowed  bool
	}{
		{"https://a.example.com", "https://a.example.com/x?y", true},
		{"https://a.example.com/prefix", "https://a.example.com/other", true},
		{"https://a.example.com", "HTTPS://A.EXAMPLE.COM:443/", true},
		{"https://a.example.com:443", "https://a.example.com", true},
		{"http://a.example.com", "http://a.example.com:80", true},
		{"https://[::1]:8443", "https://[::1]:8443/x", true},
		{"https://b\u00fccher.example", "https://b\u00fccher.example/x", true},
		{"http://a.example.com", "https://a.example.com", true},
		{"http://a.example.com:80", "https://a.example.com:443", true},
		{"https://a.example.com", "http://a.example.com", false},
		{"https://a.example.com:443", "http://a.example.com:443", false},
		{"http://a.example.com:443", "https://a.example.com", false},
		{"http://a.example.com", "https://a.example.com:80", false},
		{"https://a.example.com", "https://a.example.com:8443", false},
		{"https://a.example.com", "https://a.example.com:0443", false},
		{"https://a.example.com", "https://a.example.com.", false},
		{"https://a.example.com", "https://b.a.example.com", false},
		{"https://b.a.example.com", "https://a.example.com", false},
		{"https://a.example.com", "https://a.example.com.example.net", false},
		{"https://a.example.com", "https://a.example.com@example.net", false},
		{"https://[::1]", "https://[0:0:0:0:0:0:0:1]", false},
		{"https://b\u00fccher.example", "https://xn--bcher-kva.example", false},
		{"https://i.example.com", "https://\u0130.example.com", false},
		{"https://s.example.com", "https://\u017f.example.com", false},
		{"https://a%FF.example.com", "https://a%ff.example.com", true},
		{"https://a%FF.example.com", "https://a%FE.example.com", false},
		{"https://a%FF.example.com", "https://a%EF%BF%BD.example.com", false},
		{"https://a.example.com", "ftp://a.example.com", false},
		{"https://a.example.com", "https:x", false},
	} {
		from, err := url.Parse(c.from)
		if err != nil {
			t.Fatal(err)
		}
		to, err := url.Parse(c.to)
		if err != nil {
			t.Fatal(err)
		}
		if err := rearm.CheckOrigin(from, to); (err == nil) != c.allowed {
			t.Errorf("%s to %s: %v, want allowed %v", c.from, c.to, err, c.allowed)
		}
	}
}

// On the real transport of net/http.
func TestARefusedRedirectSendsNoRequest(t *testing.T) {
	for _, code := range everyRedirect {
		for _, op := range everyCall {
			t.Run(fmt.Sprintf("%s %d", op.name, code), func(t *testing.T) {
				var arrived atomic.Int64
				second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { arrived.Add(1) }))
				defer second.Close()
				first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == rearm.TokenPath {
						_, _ = io.WriteString(w, `{"access_token":"at","expires_in":3600}`)
						return
					}
					w.Header().Set("Location", second.URL+r.URL.Path)
					w.WriteHeader(code)
				}))
				defer first.Close()
				c, err := rearm.New(first.URL, "id", "secret")
				if err != nil {
					t.Fatal(err)
				}
				notFollowed(t, op.run(context.Background(), c), first.URL, second.URL)
				if n := arrived.Load(); n != 0 {
					t.Errorf("%d requests were sent after it, want none", n)
				}
			})
		}
	}
}
