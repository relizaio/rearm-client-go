package rearm_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"path"
	"slices"
	"strings"
	"testing"

	rearm "github.com/relizaio/rearm-client-go"
)

// Which answers are read as redirects, how their Location is read, and what becomes of them.

// onlyOwnRequests are the requests that follow no redirect, each with the client that sends it first.
var onlyOwnRequests = []struct {
	name, kind string
	run        func(c *rearm.Client) error
}{
	{"key exchange", "key", nil},
	{"identity exchange", "identity", nil},
	{"CSRF request", "legacy endpoint", nil},
	{"refresh", "refresh", nil},
	{"revoke", "refresh", func(c *rearm.Client) error { return c.Revoke(context.Background()) }},
}

// outcome sends one of onlyOwnRequests, answers it with first, and tells the error and the requests.
func outcome(t *testing.T, kind string, run func(c *rearm.Client) error, first answer) (string, []string) {
	t.Helper()
	answered := false
	h := &hosts{answer: func(v visit) answer {
		if !answered {
			answered = true
			return first
		}
		return ready(v)
	}}
	var c *rearm.Client
	var err error
	if kind == "refresh" {
		c, err = rearm.NewWithSession(home, "rt0", rearm.SessionTokens{}, nil, rearm.WithHTTPClient(h.hc()))
	} else {
		for _, k := range clientKinds {
			if k.name == kind {
				c, err = k.build(home, rearm.WithHTTPClient(h.hc()))
			}
		}
	}
	if err != nil || c == nil {
		t.Fatalf("no client %s: %v", kind, err)
	}
	if run == nil {
		run = func(c *rearm.Client) error { return rawQuery.run(context.Background(), c) }
	}
	if err := run(c); err != nil {
		return err.Error(), h.seen()
	}
	return "", h.seen()
}

func TestARequestThatFollowsNothingReadsARedirectOnlyOfItsStatuses(t *testing.T) {
	same := func(name, kind string, run func(c *rearm.Client) error, code int, location string) {
		t.Helper()
		plain := status(code)
		located := redirect(code, location)
		err, seen := outcome(t, kind, run, plain)
		got, gotSeen := outcome(t, kind, run, located)
		if got != err || !slices.Equal(gotSeen, seen) {
			t.Errorf("%s, %d with Location %s: %q after %q, without it %q after %q", name, code, location, got, gotSeen, err, seen)
		}
	}
	for _, r := range onlyOwnRequests {
		for _, code := range []int{200, 201, 300, 304, 305, 309, 400, 401, 403, 404} {
			same(r.name, r.kind, r.run, code, elsewhere+"/x")
		}
		// within the origin the answer is the one of any other status
		for _, code := range everyRedirect {
			same(r.name, r.kind, r.run, code, "/x")
			same(r.name, r.kind, r.run, code, home+":443/x")
		}
	}
}

// Each request that follows nothing, redirected to another origin by an answer with an empty body.
func TestARedirectedRequestThatFollowsNothingNamesTheTarget(t *testing.T) {
	for _, r := range onlyOwnRequests {
		for _, code := range everyRedirect {
			err, seen := outcome(t, r.kind, r.run, redirect(code, elsewhere+"/x"))
			// a call has the method and the address of the call in front
			want := "rearm: " + home + " redirects to " + elsewhere + ", and this redirect is not followed; check the configured ReARM address"
			if !strings.HasSuffix(err, want) || len(seen) != 1 {
				t.Errorf("%s %d: %q after %q, want %q after one request", r.name, code, err, seen, want)
			}
		}
	}
}

// otherStatuses carry a Location in some servers and are no redirect that is followed.
var otherStatuses = []int{200, 201, 300, 304, 305, 306, 309, 399, 400, 404, 409}

func TestACallThatIsNotRedirectedKeepsItsAnswerWhateverItsLocation(t *testing.T) {
	const unreadable = "https://other.example.net:port/x"
	run := func(op operation, first answer) string {
		h := &hosts{answer: func(v visit) answer {
			if isCall(v.path) {
				return first
			}
			return ready(v)
		}}
		c, err := rearm.New(home, "id", "secret", rearm.WithHTTPClient(h.hc()))
		if err != nil {
			t.Fatal(err)
		}
		if err := op.run(context.Background(), c); err != nil {
			return err.Error()
		}
		return ""
	}
	for _, code := range otherStatuses {
		for _, op := range []operation{rawQuery, typedQuery, fetch} {
			without := run(op, status(code))
			if got := run(op, redirect(code, unreadable)); got != without {
				t.Errorf("%s %d: %q, without the Location %q", op.name, code, got, without)
			}
		}
	}
}

func TestARedirectLocationIsReadAsNetHTTPReadsIt(t *testing.T) {
	relative := path.Dir(rearm.ProgrammaticPath) + "/moved"
	for _, code := range sameMethodOnly {
		h := &hosts{answer: func(v visit) answer {
			if v.path == rearm.ProgrammaticPath {
				return redirect(code, "moved")
			}
			return ready(v)
		}}
		c, err := rearm.New(home, "id", "secret", rearm.WithHTTPClient(h.hc()), rearm.WithoutTokenExchange())
		if err != nil {
			t.Fatal(err)
		}
		noError(t, rawChange.run(context.Background(), c))
		h.want(t, "POST "+home+rearm.ProgrammaticPath, "POST "+home+relative)
	}
	// without a Location nothing is followed, and the answer is the one of its status
	for _, code := range everyRedirect {
		h := &hosts{answer: func(v visit) answer { return status(code) }}
		c, err := rearm.New(home, "id", "secret", rearm.WithHTTPClient(h.hc()), rearm.WithoutTokenExchange())
		if err != nil {
			t.Fatal(err)
		}
		err = rawQuery.run(context.Background(), c)
		if err == nil || err.Error() != "rearm: malformed response: unexpected end of JSON input" {
			t.Errorf("%d without a Location: %T %v", code, err, err)
		}
		h.want(t, "POST "+home+rearm.ProgrammaticPath)
	}
}

// bodies is a transport that keeps the body of every answer, to see which were closed.
type bodies struct {
	next *hosts
	all  []*closing
}

func (b *bodies) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := b.next.RoundTrip(req)
	if err == nil {
		body := &closing{Reader: resp.Body}
		resp.Body = body
		b.all = append(b.all, body)
	}
	return resp, err
}

func TestTheBodyOfARedirectAnswerIsClosed(t *testing.T) {
	for _, location := range []string{"https://other.example.net:port/x", elsewhere, "/x"} {
		b := &bodies{next: &hosts{answer: func(v visit) answer { return redirect(307, location) }}}
		hc := &http.Client{Transport: b}
		c, err := rearm.NewWithSession(home, "rt0", rearm.SessionTokens{AccessToken: "held"}, nil, rearm.WithHTTPClient(hc))
		if err != nil {
			t.Fatal(err)
		}
		err = c.Revoke(context.Background())
		if (err != nil) != (location == elsewhere) {
			t.Errorf("revoke, %s: %v", location, err)
		}
		if len(b.all) != 1 || !b.all[0].closed {
			t.Errorf("revoke, %s: the body was left open", location)
		}
	}
	const unreadable = "https://other.example.net:port/x"
	for name, run := range map[string]func(hc *http.Client) error{
		"call": func(hc *http.Client) error {
			c, err := rearm.New(home, "id", "secret", rearm.WithHTTPClient(hc), rearm.WithoutTokenExchange())
			if err != nil {
				return err
			}
			return rawQuery.run(context.Background(), c)
		},
		"device login start": func(hc *http.Client) error {
			_, err := rearm.StartDeviceLogin(context.Background(), hc, home, "my-host")
			return err
		},
	} {
		b := &bodies{next: &hosts{answer: func(v visit) answer { return redirect(307, unreadable) }}}
		if err := run(&http.Client{Transport: b}); err == nil {
			t.Errorf("%s: no error", name)
		}
		if len(b.all) != 1 || !b.all[0].closed {
			t.Errorf("%s: the body was left open", name)
		}
	}
}

// failing is a transport whose requests for the call do not reach a server.
type failing struct {
	err  error
	next *hosts
}

func (f failing) RoundTrip(req *http.Request) (*http.Response, error) {
	if isCall(req.URL.Path) {
		return nil, f.err
	}
	return f.next.RoundTrip(req)
}

// Only the error of a redirect is returned bare: any other error of a typed call stays.
func TestATypedCallKeepsAnErrorThatIsNoRedirect(t *testing.T) {
	mine := errors.New("the network is away")
	c, err := rearm.New(home, "id", "secret", rearm.WithHTTPClient(&http.Client{Transport: failing{mine, &hosts{answer: ready}}}))
	if err != nil {
		t.Fatal(err)
	}
	if err := typedQuery.run(context.Background(), c); !errors.Is(err, mine) {
		t.Errorf("%v, want the error of the transport", err)
	}
}

// An address without a scheme is an https one, for the calls and for the rule.
func TestAnAddressWithoutASchemeHasTheRedirectRuleOfHTTPS(t *testing.T) {
	for _, kind := range clientKinds {
		away := false
		h := &hosts{answer: func(v visit) answer {
			if away && isCall(v.path) {
				return redirect(307, elsewhere+v.path)
			}
			return ready(v)
		}}
		c, err := kind.build("rearm.example.com", rearm.WithHTTPClient(h.hc()))
		if err != nil {
			t.Fatal(err)
		}
		noError(t, rawChange.run(context.Background(), c))
		away = true
		notFollowed(t, rawChange.run(context.Background(), c), home, elsewhere)
		for _, s := range h.seen() {
			if !strings.Contains(s, " "+home+"/") {
				t.Errorf("%s: a request went to %s", kind.name, s)
			}
		}
	}
}

// The transport alone refuses another origin for a request without a body too.
func TestTheTransportRefusesARedirectTargetForEveryMethod(t *testing.T) {
	for _, kind := range clientKinds {
		for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPost} {
			h := &hosts{answer: ready}
			c, err := kind.build(home, rearm.WithHTTPClient(h.hc()))
			if err != nil {
				t.Fatal(err)
			}
			req, err := http.NewRequest(method, elsewhere+"/api/programmatic/v1/artifact/a1/rawdownload", nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := rearm.TransportOf(c).RoundTrip(req)
			if resp != nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
			notFollowed(t, err, home, elsewhere)
			h.want(t)
		}
	}
}

// The CSRF request is read for its cookies first: with a token it sets the session whatever its status.
func TestARedirectedCSRFRequestThatSetsATokenStillSetsTheSession(t *testing.T) {
	for _, code := range everyRedirect {
		first := good(sent{kind: csrf, n: 1})
		first.status = code
		first.header.Set("Location", elsewhere+"/x")
		err, seen := outcome(t, "legacy endpoint", nil, first)
		if err != "" || len(seen) != 2 || !strings.HasPrefix(seen[1], "POST "+home+"/") {
			t.Errorf("%d: %q after %q, want the call at %s", code, err, seen, home)
		}
	}
}
