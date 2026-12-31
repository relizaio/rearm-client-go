package rearm_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	rearm "github.com/relizaio/rearm-client-go"
)

// What becomes of the caller's http.Client where a redirect is followed: its CheckRedirect, what that is
// given, its Timeout, and the Location as it is written.

func TestACallDoesNotAskTheCallersCheckRedirect(t *testing.T) {
	answers := map[string]error{"keeps the answer": http.ErrUseLastResponse, "stops": errors.New("mine"), "allows": nil}
	for _, step := range []struct{ name, address, to string }{
		{"within the origin", home, home},
		{"to https", plainHome, home},
	} {
		for says, result := range answers {
			for _, kind := range clientKinds {
				for _, op := range []operation{rawChange, fetch} {
					codes := sameMethodOnly
					if op.name == fetch.name {
						codes = everyRedirect
					}
					for _, code := range codes {
						name := fmt.Sprintf("%s, %s, %s %s %d", step.name, says, kind.name, op.name, code)
						t.Run(name, func(t *testing.T) {
							h := &hosts{answer: func(v visit) answer {
								if isCall(v.path) && !strings.HasPrefix(v.path, "/moved") {
									return redirect(code, step.to+"/moved"+v.path)
								}
								return ready(v)
							}}
							asked := 0
							hc := h.hc()
							hc.CheckRedirect = func(*http.Request, []*http.Request) error { asked++; return result }
							c, err := kind.build(step.address, rearm.WithHTTPClient(hc))
							if err != nil {
								t.Fatal(err)
							}
							noError(t, op.run(context.Background(), c))
							if asked != 0 {
								t.Errorf("the caller's CheckRedirect was asked %d times, want none", asked)
							}
							seen := h.seen()
							if last := seen[len(seen)-1]; !strings.Contains(last, " "+step.to+"/moved/") {
								t.Errorf("requests %q, want the redirect followed", seen)
							}
						})
					}
				}
			}
		}
	}
}

// The device login does ask it, about each step the rule allows, with every request before that step.
func TestADeviceLoginGivesTheCallersCheckRedirectTheWholeChain(t *testing.T) {
	for path, call := range map[string]func(hc *http.Client, address string) error{
		rearm.DeviceCodePath: func(hc *http.Client, address string) error {
			_, err := rearm.StartDeviceLogin(context.Background(), hc, address, "my-host")
			return err
		},
		rearm.TokenPath: func(hc *http.Client, address string) error {
			_, err := rearm.PollDeviceLogin(context.Background(), hc, address, "d1")
			return err
		},
	} {
		chain := []string{plainHome + path, home + path, home + "/one", home + "/two"}
		h := &hosts{answer: func(v visit) answer {
			at := slices.Index(chain, v.origin+v.path)
			if at >= 0 && at < len(chain)-1 {
				return redirect(307, chain[at+1])
			}
			return ready(visit{origin: v.origin, path: path})
		}}
		var given []string
		hc := h.hc()
		hc.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			step := req.URL.String() + " after"
			for _, before := range via {
				step += " " + before.URL.String()
			}
			given = append(given, step)
			return nil
		}
		noError(t, call(hc, plainHome))
		want := []string{
			chain[1] + " after " + chain[0],
			chain[2] + " after " + chain[0] + " " + chain[1],
			chain[3] + " after " + chain[0] + " " + chain[1] + " " + chain[2],
		}
		if !slices.Equal(given, want) {
			t.Errorf("%s: asked about\n  %s\nwant\n  %s", path, strings.Join(given, "\n  "), strings.Join(want, "\n  "))
		}
		h.want(t, "POST "+chain[0], "POST "+chain[1], "POST "+chain[2], "POST "+chain[3])
	}
}

// through is the hosts transport with a look at each request before it is sent.
type through struct {
	next *hosts
	see  func(req *http.Request)
}

func (s through) RoundTrip(req *http.Request) (*http.Response, error) {
	s.see(req)
	return s.next.RoundTrip(req)
}

// Every request has the time the caller's http.Client gives it, and none when that client gives none.
// The clock of a bubble stands still, so the time left is the whole Timeout.
func TestTheRequestsHaveTheTimeoutOfTheCallersClient(t *testing.T) {
	calls := map[string]func(t *testing.T, hc *http.Client){
		"device login start": func(t *testing.T, hc *http.Client) {
			_, err := rearm.StartDeviceLogin(context.Background(), hc, plainHome, "my-host")
			noError(t, err)
		},
		"device login poll": func(t *testing.T, hc *http.Client) {
			_, err := rearm.PollDeviceLogin(context.Background(), hc, plainHome, "d1")
			noError(t, err)
		},
	}
	for _, kind := range clientKinds {
		calls[kind.name] = func(t *testing.T, hc *http.Client) {
			c, err := kind.build(plainHome, rearm.WithHTTPClient(hc))
			if err != nil {
				t.Fatal(err)
			}
			noError(t, rawChange.run(context.Background(), c))
		}
	}
	for name, call := range calls {
		for _, timeout := range []time.Duration{0, 5 * time.Second, 77 * time.Second} {
			bubble(t, fmt.Sprintf("%s %s", name, timeout), func(t *testing.T) {
				h := &hosts{answer: func(v visit) answer {
					// one redirect for the call, so that the request after it is seen too
					if v.origin == plainHome && (isCall(v.path) || strings.HasPrefix(name, "device")) {
						return redirect(307, home+v.path)
					}
					return ready(v)
				}}
				// each request: how long it has, -1 without a deadline
				var left []time.Duration
				hc := &http.Client{Timeout: timeout, Transport: through{h, func(req *http.Request) {
					d, ok := req.Context().Deadline()
					if !ok {
						left = append(left, -1)
						return
					}
					left = append(left, time.Until(d))
				}}}
				call(t, hc)
				want := timeout
				if timeout == 0 {
					want = -1
				}
				if len(left) < 2 || !slices.Equal(left, slices.Repeat([]time.Duration{want}, len(left))) {
					t.Errorf("the requests have %v, want %v each", left, want)
				}
			})
		}
	}
}

func TestALocationIsFollowedAsItIsWritten(t *testing.T) {
	anyPath := func(string) bool { return true }
	for _, l := range []struct{ name, address, location, arrives string }{
		{"a relative one", home, "/Moved/AbC?Ticket=XyZ", home + "/Moved/AbC?Ticket=XyZ"},
		{"a whole address", home, home + "/Moved/AbC%2Fd?Q=Y", home + "/Moved/AbC%2Fd?Q=Y"},
		{"to https", plainHome, home + "/Moved/AbC", home + "/Moved/AbC"},
	} {
		// counted picks the request that is redirected: the call of a client, any request of a device login
		run := func(t *testing.T, code int, counted func(path string) bool, call func(hc *http.Client) error) {
			t.Helper()
			var sentTo []string
			h := &hosts{}
			redirected := false
			path := ""
			h.answer = func(v visit) answer {
				if counted(v.path) && !redirected {
					redirected, path = true, v.path
					return redirect(code, l.location)
				}
				if redirected {
					v.path = path
				}
				return ready(v)
			}
			hc := &http.Client{Transport: through{h, func(req *http.Request) { sentTo = append(sentTo, req.URL.String()) }}}
			noError(t, call(hc))
			if len(sentTo) == 0 || sentTo[len(sentTo)-1] != l.arrives {
				t.Errorf("%d: requests to %q, want %q last", code, sentTo, l.arrives)
			}
		}
		for _, kind := range clientKinds {
			for _, op := range []operation{rawChange, fetch} {
				t.Run(l.name+", "+kind.name+" "+op.name, func(t *testing.T) {
					run(t, 307, isCall, func(hc *http.Client) error {
						c, err := kind.build(l.address, rearm.WithHTTPClient(hc))
						if err != nil {
							return err
						}
						return op.run(context.Background(), c)
					})
				})
			}
		}
		t.Run(l.name+", device login start", func(t *testing.T) {
			run(t, 307, anyPath, func(hc *http.Client) error {
				_, err := rearm.StartDeviceLogin(context.Background(), hc, l.address, "my-host")
				return err
			})
		})
		t.Run(l.name+", device login poll", func(t *testing.T) {
			run(t, 308, anyPath, func(hc *http.Client) error {
				_, err := rearm.PollDeviceLogin(context.Background(), hc, l.address, "d1")
				return err
			})
		})
	}
}
