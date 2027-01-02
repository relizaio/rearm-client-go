package rearm_test

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	rearm "github.com/relizaio/rearm-client-go"
	"github.com/relizaio/rearm-client-go/sessiontest"
)

// What the README says about a client whose whole address redirects, on real connections: a client that
// makes a token or CSRF request before its call fails there, and any other client works through the step
// to https until it has to make one.

func TestAClientWhoseWholeAddressRedirects(t *testing.T) {
	const address, onHTTPS, away = "http://example.com", "https://example.com", "https://www.example.com"
	bg := context.Background()
	held := rearm.SessionTokens{AccessToken: "held", AccessTokenExpiry: time.Now().Add(time.Hour)}
	expired := rearm.SessionTokens{AccessToken: "held", AccessTokenExpiry: time.Now().Add(-time.Hour)}
	type client struct {
		name string
		// before is the request before the first call, renewal the one after a refused call; "" for none
		before, renewal string
		build           func(hc *http.Client) (*rearm.Client, error)
	}
	csrfRequest := "GET " + address + "/api/manual/v1/fetchCsrf"
	tokenRequest := "POST " + address + rearm.TokenPath
	var store rearm.TokenStore // the store of the client with a stored token built last
	clients := []client{
		{"key with a stored token", "", tokenRequest, func(hc *http.Client) (*rearm.Client, error) {
			store = sessiontest.NewMemoryTokenStore(held)
			return rearm.New(address, "id", "secret", rearm.WithHTTPClient(hc), rearm.WithTokenStore(store))
		}},
		{"session without an access token", tokenRequest, "", func(hc *http.Client) (*rearm.Client, error) {
			return rearm.NewWithSession(address, "rt0", rearm.SessionTokens{}, nil, rearm.WithHTTPClient(hc))
		}},
		{"session with an expired access token", tokenRequest, "", func(hc *http.Client) (*rearm.Client, error) {
			return rearm.NewWithSession(address, "rt0", expired, nil, rearm.WithHTTPClient(hc))
		}},
	}
	for _, kind := range clientKinds {
		c := client{name: kind.name, build: func(hc *http.Client) (*rearm.Client, error) {
			return kind.build(address, rearm.WithHTTPClient(hc))
		}}
		switch kind.name {
		case "key without the exchange":
			c.renewal = csrfRequest
		case "session":
			c.renewal = tokenRequest
		default:
			method, path, _ := strings.Cut(kind.first, " ")
			c.before = method + " " + address + path
		}
		clients = append(clients, c)
	}

	n := newNetwork(t, address, onHTTPS, away)
	hc := n.hc(t)
	to := func(target string, answerThere func(v visit) answer, code int) func(v visit) answer {
		return func(v visit) answer {
			if v.origin == address {
				return redirect(code, target+v.path)
			}
			return answerThere(v)
		}
	}
	arrived := func(t *testing.T, want ...string) {
		t.Helper()
		visits, _ := n.arrived()
		var got []string
		for _, v := range visits {
			got = append(got, v.String())
		}
		if !slices.Equal(got, want) {
			t.Errorf("requests\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
		}
	}
	for _, c := range clients {
		for _, op := range everyCall {
			path, method, codes := rearm.ProgrammaticPath, http.MethodPost, sameMethodOnly
			if op.name == fetch.name {
				path, method, codes = "/api/programmatic/v1/artifact/a1/rawdownload", http.MethodGet, everyRedirect
			}
			first, second := method+" "+address+path, method+" "+onHTTPS+path
			for _, code := range codes {
				t.Run(fmt.Sprintf("%s %s %d", c.name, op.name, code), func(t *testing.T) {
					build := func() *rearm.Client {
						t.Helper()
						client, err := c.build(hc)
						if err != nil {
							t.Fatal(err)
						}
						return client
					}

					n.start(to(onHTTPS, ready, code))
					client := build()
					if c.before != "" {
						notFollowed(t, op.run(bg, client), address, onHTTPS)
						arrived(t, c.before)

						n.start(to(away, ready, code))
						notFollowed(t, op.run(bg, build()), address, away)
						arrived(t, c.before)
						return
					}
					// each call starts at the http address again
					noError(t, op.run(bg, client))
					noError(t, op.run(bg, client))
					arrived(t, first, second, first, second)

					// the held token has to be renewed
					if c.renewal == tokenRequest {
						if c.name == "key with a stored token" {
							release, err := store.Lock(bg)
							if err != nil {
								t.Fatal(err)
							}
							noError(t, store.Save(expired))
							release()
						}
						rearm.ExpireAccessToken(client)
						n.start(to(onHTTPS, ready, code))
						notFollowed(t, op.run(bg, client), address, onHTTPS)
						arrived(t, c.renewal)
					}

					// the call is refused there, so the client makes the request that follows nothing
					refusals := []int{http.StatusUnauthorized}
					if c.renewal == csrfRequest {
						refusals = append(refusals, http.StatusForbidden, http.StatusNotFound)
					}
					for _, refusal := range refusals {
						n.start(to(onHTTPS, func(visit) answer { return status(refusal) }, code))
						err := op.run(bg, build())
						if op.name == fetch.name && c.name == "key with a stored token" {
							// this client downloads with the key, which has nothing to renew, so the answer stands
							const want = "rearm: artifact download failed with status 401"
							if err == nil || err.Error() != want {
								t.Errorf("%v\nwant %q", err, want)
							}
							arrived(t, first, second)
						} else {
							notFollowed(t, err, address, onHTTPS)
							arrived(t, first, second, c.renewal)
						}
					}

					// another origin is refused at the call
					n.start(to(away, ready, code))
					notFollowed(t, op.run(bg, build()), address, away)
					arrived(t, first)
				})
			}
		}
	}
}
