package rearm_test

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"testing"

	rearm "github.com/relizaio/rearm-client-go"
)

// Two hosts that differ in a byte or more are two hosts, wherever the rule for redirects is applied: the
// redirect of a call, the transport of a client, the requests that follow no redirect and the device
// login. A redirect from one to the other is refused, also on the step from http to https.

// twoHosts are pairs of hosts that are close to each other. Every pair is tried in both directions.
var twoHosts = []struct{ name, one, other string }{
	{"the last byte", "192.0.2.1", "192.0.2.2"},
	{"one byte more at the end", "192.0.2.1", "192.0.2.10"},
	{"the last byte of a name", "rearm-a", "rearm-b"},
	{"a name and its beginning", "rearm", "rear"},
	{"a longer name that begins with the other", "example.com", "example.com.example.net"},
	{"the first byte", "a.example.com", "b.example.com"},
	{"one byte more at the start", "ww.example.com", "www.example.com"},
	{"a longer name that ends with the other", "example.com", "www.example.com"},
	{"a byte in the middle", "www1.example.com", "www2.example.com"},
	{"the last byte of an IPv6 address", "[2001:db8::1]", "[2001:db8::2]"},
	{"one byte more on an IPv6 address", "[2001:db8::1]", "[2001:db8::10]"},
}

// hostStep is a redirect from one of two hosts to the other.
type hostStep struct{ name, from, to string }

// hostSteps are the steps between two hosts, each way, within each scheme and from http to https.
func hostSteps() []hostStep {
	var out []hostStep
	for _, pair := range twoHosts {
		for _, hosts := range [][2]string{{pair.one, pair.other}, {pair.other, pair.one}} {
			for _, schemes := range [][2]string{{"https", "https"}, {"http", "http"}, {"http", "https"}} {
				from, to := schemes[0]+"://"+hosts[0], schemes[1]+"://"+hosts[1]
				out = append(out, hostStep{pair.name + ", " + from + " to " + to, from, to})
			}
		}
	}
	return out
}

func TestARedirectToAHostThatDiffersIsRefused(t *testing.T) {
	for _, step := range hostSteps() {
		t.Run(step.name, func(t *testing.T) {
			from, err := url.Parse(step.from)
			if err != nil {
				t.Fatal(err)
			}
			to, err := url.Parse(step.to)
			if err != nil {
				t.Fatal(err)
			}
			notFollowed(t, rearm.CheckOrigin(from, to), step.from, step.to)
			noError(t, rearm.CheckOrigin(from, from))
			noError(t, rearm.CheckOrigin(to, to))
		})
	}
}

func TestACallIsNotRedirectedToAHostThatDiffers(t *testing.T) {
	for _, step := range hostSteps() {
		for _, kind := range clientKinds {
			t.Run(step.name+", "+kind.name, func(t *testing.T) {
				h := &hosts{answer: func(v visit) answer {
					if v.origin == step.from && isCall(v.path) {
						return redirect(307, step.to+v.path)
					}
					return ready(v)
				}}
				c, err := kind.build(step.from, rearm.WithHTTPClient(h.hc()))
				if err != nil {
					t.Fatal(err)
				}
				notFollowed(t, rawChange.run(context.Background(), c), step.from, step.to)
				want := []string{"POST " + step.from + kind.graphQL}
				if kind.first != "" {
					want = append([]string{requestOn(step.from, kind.first)}, want...)
				}
				h.want(t, want...)
			})
		}
	}
}

func TestTheTransportRefusesAHostThatDiffers(t *testing.T) {
	for _, step := range hostSteps() {
		for _, kind := range clientKinds {
			t.Run(step.name+", "+kind.name, func(t *testing.T) {
				h := &hosts{answer: ready}
				c, err := kind.build(step.from, rearm.WithHTTPClient(h.hc()))
				if err != nil {
					t.Fatal(err)
				}
				req, err := http.NewRequest(http.MethodGet, step.to+rearm.ProgrammaticPath, nil)
				if err != nil {
					t.Fatal(err)
				}
				_, err = rearm.TransportOf(c).RoundTrip(req)
				notFollowed(t, err, step.from, step.to)
				h.want(t)
			})
		}
	}
}

// The token requests, the CSRF request and Revoke follow nothing, and name the other host as the target.
func TestARequestThatFollowsNothingNamesAHostThatDiffers(t *testing.T) {
	for _, step := range hostSteps() {
		away := func() *hosts {
			return &hosts{answer: func(v visit) answer { return redirect(307, step.to+v.path) }}
		}
		for _, kind := range clientKinds {
			if kind.first == "" {
				continue
			}
			t.Run(step.name+", "+kind.name, func(t *testing.T) {
				h := away()
				c, err := kind.build(step.from, rearm.WithHTTPClient(h.hc()))
				if err != nil {
					t.Fatal(err)
				}
				notFollowed(t, rawChange.run(context.Background(), c), step.from, step.to)
				h.want(t, requestOn(step.from, kind.first))
			})
		}
		t.Run(step.name+", session", func(t *testing.T) {
			h := away()
			c, err := rearm.NewWithSession(step.from, "rt0", rearm.SessionTokens{}, nil, rearm.WithHTTPClient(h.hc()))
			if err != nil {
				t.Fatal(err)
			}
			notFollowed(t, rawChange.run(context.Background(), c), step.from, step.to)
			notFollowed(t, c.Revoke(context.Background()), step.from, step.to)
			h.want(t, "POST "+step.from+rearm.TokenPath, "POST "+step.from+rearm.RevokePath)
		})
	}
}

func TestADeviceLoginIsNotRedirectedToAHostThatDiffers(t *testing.T) {
	for _, step := range hostSteps() {
		t.Run(step.name, func(t *testing.T) {
			h := &hosts{answer: func(v visit) answer {
				if v.origin == step.from {
					return redirect(307, step.to+v.path)
				}
				return ready(v)
			}}
			_, err := rearm.StartDeviceLogin(context.Background(), h.hc(), step.from, "my-host")
			notFollowed(t, err, step.from, step.to)
			_, err = rearm.PollDeviceLogin(context.Background(), h.hc(), step.from, "d1")
			notFollowed(t, err, step.from, step.to)
			h.want(t, "POST "+step.from+rearm.DeviceCodePath, "POST "+step.from+rearm.TokenPath)
		})
	}
}

// The error writes both hosts as they were written: the comparison is without case, the message is not.
func TestTheErrorKeepsTheHostsAsTheyAreWritten(t *testing.T) {
	const address, target = "https://ReARM.example.com", "https://WWW.Example.NET:8443"
	for _, kind := range clientKinds {
		t.Run(kind.name, func(t *testing.T) {
			// the call of a client with no request before it, else that request
			h := &hosts{answer: func(v visit) answer { return redirect(307, target+"/x") }}
			c, err := kind.build(address, rearm.WithHTTPClient(h.hc()))
			if err != nil {
				t.Fatal(err)
			}
			notFollowed(t, rawChange.run(context.Background(), c), address, target)
		})
	}
}

// requestOn is a request written as "METHOD path", sent to the origin, in the form of visit.String.
func requestOn(origin, request string) string {
	var method, path string
	if _, err := fmt.Sscan(request, &method, &path); err != nil {
		panic(err)
	}
	return method + " " + origin + path
}
