package rearm_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	rearm "github.com/relizaio/rearm-client-go"
)

// The rule for redirects on real connections: every kind of request, each origin with a server of its
// own on loopback, and the transport of net/http.

// network connects the names and ports of origins to servers on loopback, and keeps what arrives there.
type network struct {
	servers map[string]*httptest.Server
	roots   *x509.CertPool

	mu     sync.Mutex
	answer func(v visit) answer
	visits []visit
	dialed []string // origins, one entry for each connection
}

// newNetwork starts a server for each origin; the certificate of httptest names example.com and its subdomains.
func newNetwork(t *testing.T, origins ...string) *network {
	n := &network{servers: map[string]*httptest.Server{}, roots: x509.NewCertPool()}
	for _, o := range origins {
		s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { n.serve(o, w, r) }))
		if strings.HasPrefix(o, "https:") {
			s.StartTLS()
			n.roots.AddCert(s.Certificate())
		} else {
			s.Start()
		}
		t.Cleanup(s.Close)
		n.servers[o] = s
	}
	return n
}

func (n *network) serve(origin string, w http.ResponseWriter, r *http.Request) {
	b, err := io.ReadAll(r.Body)
	if err != nil {
		w.WriteHeader(http.StatusTeapot)
		return
	}
	v := visit{origin: origin, method: r.Method, path: r.URL.Path, header: r.Header.Clone(), body: string(b)}
	n.mu.Lock()
	n.visits = append(n.visits, v)
	a := n.answer(v)
	n.mu.Unlock()
	for name, values := range a.header {
		w.Header()[name] = values
	}
	w.WriteHeader(a.status)
	_, _ = io.WriteString(w, a.body)
}

// start forgets what arrived so far and sets the answers of the servers.
func (n *network) start(answer func(v visit) answer) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.answer, n.visits, n.dialed = answer, nil, nil
}

func (n *network) arrived() (visits []visit, dialed []string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.visits), slices.Clone(n.dialed)
}

// dial opens a connection to the server of the origin with this scheme, name and port.
func (n *network) dial(ctx context.Context, scheme, address string) (net.Conn, error) {
	origin := scheme + "://" + strings.TrimSuffix(address, map[string]string{"http": ":80", "https": ":443"}[scheme])
	n.mu.Lock()
	n.dialed = append(n.dialed, origin)
	n.mu.Unlock()
	s, ok := n.servers[origin]
	if !ok {
		return nil, fmt.Errorf("no server for %s", origin)
	}
	return (&net.Dialer{}).DialContext(ctx, "tcp", s.Listener.Addr().String())
}

func (n *network) hc(t *testing.T) *http.Client {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, address string) (net.Conn, error) { return n.dial(ctx, "http", address) },
		DialTLSContext: func(ctx context.Context, _, address string) (net.Conn, error) {
			conn, err := n.dial(ctx, "https", address)
			if err != nil {
				return nil, err
			}
			name, _, err := net.SplitHostPort(address)
			if err != nil {
				return nil, err
			}
			c := tls.Client(conn, &tls.Config{ServerName: name, RootCAs: n.roots})
			return c, c.HandshakeContext(ctx)
		},
	}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr, Timeout: 60 * time.Second}
}

// request is one kind of request the library sends.
type request struct {
	name, path string
	follows    bool // redirects within the origin
	run        func(hc *http.Client, address string) error
}

// everyRequest is every kind of request that can meet a redirect: each call of each kind of client, the
// requests a client makes on its own, and the two of the device login.
func everyRequest() []request {
	bg := context.Background()
	var out []request
	for _, kind := range clientKinds {
		for _, op := range everyCall {
			path := kind.graphQL
			if op.name == fetch.name {
				path = "/api/programmatic/v1/artifact/a1/rawdownload"
			}
			out = append(out, request{kind.name + " " + op.name, path, true, func(hc *http.Client, address string) error {
				c, err := kind.build(address, rearm.WithHTTPClient(hc))
				if err != nil {
					return err
				}
				return op.run(bg, c)
			}})
		}
		if kind.first != "" {
			_, path, _ := strings.Cut(kind.first, " ")
			out = append(out, request{kind.name + " before the first call", path, false, func(hc *http.Client, address string) error {
				c, err := kind.build(address, rearm.WithHTTPClient(hc))
				if err != nil {
					return err
				}
				return rawChange.run(bg, c)
			}})
		}
	}
	session := func(hc *http.Client, address string) (*rearm.Client, error) {
		return rearm.NewWithSession(address, "rt0", rearm.SessionTokens{}, nil, rearm.WithHTTPClient(hc))
	}
	return append(out,
		request{"session refresh", rearm.TokenPath, false, func(hc *http.Client, address string) error {
			c, err := session(hc, address)
			if err != nil {
				return err
			}
			return rawQuery.run(bg, c)
		}},
		request{"revoke", rearm.RevokePath, false, func(hc *http.Client, address string) error {
			c, err := session(hc, address)
			if err != nil {
				return err
			}
			return c.Revoke(bg)
		}},
		request{"device login start", rearm.DeviceCodePath, true, func(hc *http.Client, address string) error {
			_, err := rearm.StartDeviceLogin(bg, hc, address, "my-host")
			return err
		}},
		request{"device login poll", rearm.TokenPath, true, func(hc *http.Client, address string) error {
			l, err := rearm.PollDeviceLogin(bg, hc, address, "d1")
			if err == nil && l.Status != rearm.DeviceDelivered {
				err = fmt.Errorf("status %s: %s", l.Status, l.Description)
			}
			return err
		}})
}

// moved redirects the request for path at address to target, which stands before the same path.
func moved(address, path, target string, code int) func(v visit) answer {
	return func(v visit) answer {
		if v.origin == address && v.path == path {
			return redirect(code, target+path)
		}
		v.path = strings.TrimPrefix(v.path, "/moved")
		return ready(v)
	}
}

func TestEveryRequestStaysInItsOrigin(t *testing.T) {
	for _, c := range []struct{ name, address, target string }{
		{"another host", "https://example.com:8443", "https://www.example.com:8443"},
		{"another port", "https://example.com:8443", "https://example.com:9443"},
		{"http", "https://example.com:8443", "http://example.com:8443"},
		{"https on a port of its own", "http://example.com:8443", "https://example.com:8443"},
	} {
		n := newNetwork(t, c.address, c.target)
		hc := n.hc(t)
		for _, r := range everyRequest() {
			for _, code := range everyRedirect {
				t.Run(fmt.Sprintf("%s %s %d", c.name, r.name, code), func(t *testing.T) {
					n.start(moved(c.address, r.path, c.target, code))
					notFollowed(t, r.run(hc, c.address), c.address, c.target)
					visits, dialed := n.arrived()
					redirected := 0
					for _, v := range visits {
						if v.origin != c.address {
							t.Errorf("%s arrived", v)
						}
						if v.path == r.path {
							redirected++
						}
					}
					if redirected != 1 {
						t.Errorf("%d requests for %s, want one", redirected, r.path)
					}
					if slices.Contains(dialed, c.target) {
						t.Errorf("a connection to %s was opened", c.target)
					}
				})
			}
		}
	}
}

func TestEveryRequestWithinItsOriginArrivesAsItWasSent(t *testing.T) {
	const address, onHTTP, onHTTPS = "https://example.com:8443", "http://example.com", "https://example.com"
	for _, c := range []struct {
		name, address, target, arrives string
	}{
		{"a path", address, "/moved", address},
		{"a whole address", address, address + "/moved", address},
		{"from http to https", onHTTP, onHTTPS + "/moved", onHTTPS},
	} {
		n := newNetwork(t, slices.Compact([]string{c.address, c.arrives})...)
		hc := n.hc(t)
		for _, r := range everyRequest() {
			for _, code := range everyRedirect {
				t.Run(fmt.Sprintf("%s %s %d", c.name, r.name, code), func(t *testing.T) {
					n.start(moved(c.address, r.path, c.target, code))
					err := r.run(hc, c.address)
					var from, to []visit
					visits, _ := n.arrived()
					for _, v := range visits {
						switch v.path {
						case r.path:
							from = append(from, v)
						case "/moved" + r.path:
							to = append(to, v)
						}
					}
					if len(from) != 1 {
						t.Fatalf("%d requests for %s, want one", len(from), r.path)
					}
					if !r.follows {
						if len(to) != 0 {
							t.Errorf("%s arrived", to[0])
						}
						var re *rearm.RedirectError
						if want := c.address != c.arrives; errors.As(err, &re) != want {
							t.Errorf("%v, want a RedirectError: %v", err, want)
						}
						return
					}
					if len(to) != 1 {
						t.Fatalf("%d requests after the redirect, want one (%v)", len(to), err)
					}
					want := from[0]
					want.origin, want.path = c.arrives, to[0].path
					if want.method != http.MethodGet && !slices.Contains(sameMethodOnly, code) {
						// net/http makes a GET of it, without the body and what describes the body
						want.method, want.body = http.MethodGet, ""
						want.header.Del("Content-Type")
						want.header.Del("Content-Length")
					} else {
						noError(t, err)
					}
					if to[0].String() != want.String() || to[0].body != want.body {
						t.Errorf("%s with %q arrived, want %s with %q", to[0], to[0].body, want, want.body)
					}
					to[0].header.Del("Referer") // net/http adds it
					if got, want := url.Values(to[0].header).Encode(), url.Values(want.header).Encode(); got != want {
						t.Errorf("header\n%s\nwant\n%s", got, want)
					}
				})
			}
		}
	}
}
