package rearm_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strconv"
	"strings"
	"testing"

	rearm "github.com/relizaio/rearm-client-go"
)

// Which steps the rule for redirects takes, how long a chain may be, and what goes with the rule of
// the caller's http.Client.

func TestWhatARedirectMayChange(t *testing.T) {
	for _, c := range []struct {
		from, to string
		allowed  bool
	}{
		{"https://az.example.com", "https://AZ.EXAMPLE.COM", true},
		// the step to https is from http and to https, each on its default port
		{"http://a.example.com", "https://a.example.com:443", true},
		{"https://a.example.com:80", "https://a.example.com", false},
		{"ftp://a.example.com:80", "https://a.example.com", false},
		{"http://a.example.com", "http://a.example.com:443", false},
		{"http://a.example.com", "ftp://a.example.com:443", false},
		{"http://a.example.com:79", "https://a.example.com", false},
		{"http://a.example.com:81", "https://a.example.com", false},
		{"http://a.example.com", "https://a.example.com:442", false},
		{"http://a.example.com", "https://a.example.com:444", false},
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

// steps answers the requests that counted accepts with a redirect, count times within the origin,
// then once more to last when last is set, and then well.
func steps(counted func(path string) bool, count int, last string) *hosts {
	return &hosts{answer: func(v visit) answer {
		if !counted(v.path) {
			return ready(v)
		}
		_, at, _ := strings.Cut(v.path, "/step")
		n, _ := strconv.Atoi(at)
		switch {
		case n < count:
			return redirect(307, "/step"+strconv.Itoa(n+1))
		case last != "":
			return redirect(307, last)
		}
		return ready(visit{origin: v.origin, path: rearm.TokenPath})
	}}
}

func TestTheTenthRedirectIsNotFollowed(t *testing.T) {
	allow := func(*http.Request, []*http.Request) error { return nil }
	for _, call := range []struct {
		name string
		run  func(hc *http.Client) error
	}{
		{"call", func(hc *http.Client) error {
			c, err := rearm.New(home, "id", "secret", rearm.WithHTTPClient(hc))
			if err != nil {
				return err
			}
			return rawChange.run(context.Background(), c)
		}},
		{"device login start", func(hc *http.Client) error {
			_, err := rearm.StartDeviceLogin(context.Background(), hc, home, "my-host")
			return err
		}},
		{"device login poll", func(hc *http.Client) error {
			_, err := rearm.PollDeviceLogin(context.Background(), hc, home, "d1")
			return err
		}},
		{"device login start, the caller allows all", func(hc *http.Client) error {
			hc.CheckRedirect = allow
			_, err := rearm.StartDeviceLogin(context.Background(), hc, home, "my-host")
			return err
		}},
	} {
		t.Run(call.name, func(t *testing.T) {
			// requests for the call itself: a client's token request is not one of them
			counted := isCall
			if strings.HasPrefix(call.name, "device") {
				counted = func(string) bool { return true }
			}
			sent := func(h *hosts) (n int) {
				for _, v := range h.visits {
					if counted(v.path) {
						n++
					}
				}
				return n
			}
			ok := func(err error) bool {
				// the good answer of these servers is a token, which the start of a login cannot read
				return err == nil || err.Error() == "rearm: start login: malformed response"
			}
			h := steps(counted, 9, "")
			if err := call.run(h.hc()); !ok(err) || sent(h) != 10 {
				t.Errorf("9 redirects: %v after %d requests, want success after 10", err, sent(h))
			}
			h = steps(counted, 10, "")
			if err := call.run(h.hc()); err == nil || !strings.HasSuffix(err.Error(), "stopped after 10 redirects") || sent(h) != 10 {
				t.Errorf("10 redirects: %v after %d requests, want the limit after 10", err, sent(h))
			}
			for _, before := range []int{8, 9} {
				h = steps(counted, before, elsewhere+"/next")
				notFollowed(t, call.run(h.hc()), home, elsewhere)
				if sent(h) != before+1 {
					t.Errorf("%d redirects and one away: %d requests, want %d", before, sent(h), before+1)
				}
			}
		})
	}
}

func TestADeviceLoginRedirectRuleIsAskedBeforeACallerThatAllowsAll(t *testing.T) {
	for _, code := range everyRedirect {
		h := &hosts{answer: func(v visit) answer {
			if v.origin == home {
				return redirect(code, elsewhere+v.path)
			}
			return ready(v)
		}}
		hc := h.hc()
		hc.CheckRedirect = func(*http.Request, []*http.Request) error { return nil }
		_, err := rearm.StartDeviceLogin(context.Background(), hc, home, "my-host")
		notFollowed(t, err, home, elsewhere)
		_, err = rearm.PollDeviceLogin(context.Background(), hc, home, "d1")
		notFollowed(t, err, home, elsewhere)
		h.want(t, "POST "+home+rearm.DeviceCodePath, "POST "+home+rearm.TokenPath)
	}
}

// seenBy is a transport that keeps, for every request, its cookies and whether it has a deadline.
type seenBy struct {
	next    *hosts
	cookies []string
	bounded []bool
}

func (s *seenBy) RoundTrip(req *http.Request) (*http.Response, error) {
	_, bounded := req.Context().Deadline()
	s.cookies = append(s.cookies, req.Header.Get("Cookie"))
	s.bounded = append(s.bounded, bounded)
	return s.next.RoundTrip(req)
}

// withJar is an http.Client with a timeout and a cookie for home in its jar.
func withJar(t *testing.T, rt http.RoundTripper) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(home)
	if err != nil {
		t.Fatal(err)
	}
	jar.SetCookies(u, []*http.Cookie{{Name: "mine", Value: "1", Path: "/"}})
	return &http.Client{Transport: rt, Timeout: (&hosts{}).hc().Timeout, Jar: jar}
}

// A client takes the Timeout and the Transport of the caller's http.Client, and not its jar.
func TestAClientWithTheRedirectRuleTakesTheTimeoutAndNotTheJar(t *testing.T) {
	for _, kind := range clientKinds {
		for _, op := range everyCall {
			s := &seenBy{next: &hosts{answer: ready}}
			c, err := kind.build(home, rearm.WithHTTPClient(withJar(t, s)))
			if err != nil {
				t.Fatal(err)
			}
			noError(t, op.run(context.Background(), c))
			for i, cookie := range s.cookies {
				if strings.Contains(cookie, "mine=1") || !s.bounded[i] {
					t.Errorf("%s %s request %d: cookies %q, deadline %v", kind.name, op.name, i, cookie, s.bounded[i])
				}
			}
		}
	}
}

// The device login uses the caller's http.Client whole, and leaves it as it was.
func TestADeviceLoginWithTheRedirectRuleUsesTheWholeClient(t *testing.T) {
	for name, call := range map[string]func(*http.Client) error{
		"start": func(hc *http.Client) error {
			_, err := rearm.StartDeviceLogin(context.Background(), hc, home, "my-host")
			return err
		},
		"poll": func(hc *http.Client) error {
			_, err := rearm.PollDeviceLogin(context.Background(), hc, home, "d1")
			return err
		},
	} {
		s := &seenBy{next: &hosts{answer: ready}}
		hc := withJar(t, s)
		noError(t, call(hc))
		if got, want := fmt.Sprint(s.cookies, s.bounded), "[mine=1] [true]"; got != want {
			t.Errorf("%s: cookies and deadline %s, want %s", name, got, want)
		}
		if hc.Transport != http.RoundTripper(s) || hc.CheckRedirect != nil || hc.Jar == nil || hc.Timeout != (&hosts{}).hc().Timeout {
			t.Errorf("%s: the caller's http.Client was changed", name)
		}
	}
}
