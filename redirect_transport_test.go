package rearm_test

import (
	"io"
	"net/http"
	"strings"
	"testing"

	rearm "github.com/relizaio/rearm-client-go"
)

// The transport of a client refuses another origin by itself, without the CheckRedirect in front of it:
// for a client built with an http or an https address, on a default port or not, on every path.

// transportOrigins are addresses of clients, each with origins its transport refuses and takes.
var transportOrigins = []struct {
	address        string
	refused, taken []string
}{
	{"https://rearm.example.com", []string{
		"https://other.example.net", "https://a.rearm.example.com", "https://rearm.example.com:8443",
		"http://rearm.example.com", "http://rearm.example.com:443", "http://other.example.net",
	}, []string{"https://rearm.example.com", "https://rearm.example.com:443"}},
	{"http://rearm.example.com", []string{
		"http://other.example.net", "http://a.rearm.example.com", "http://rearm.example.com:8080",
		"http://rearm.example.com:443", "https://other.example.net", "https://rearm.example.com:8443",
	}, []string{"http://rearm.example.com", "http://rearm.example.com:80", "https://rearm.example.com"}},
	{"https://rearm.example.com:8443", []string{
		"https://rearm.example.com", "https://other.example.net:8443", "http://rearm.example.com:8443",
	}, []string{"https://rearm.example.com:8443"}},
	{"http://rearm.example.com:8080", []string{
		"http://rearm.example.com", "http://other.example.net:8080", "https://rearm.example.com",
		"https://rearm.example.com:8080",
	}, []string{"http://rearm.example.com:8080"}},
}

// transportPaths are paths a redirect could name; the rule does not look at them.
var transportPaths = []string{
	rearm.ProgrammaticPath, rearm.LegacyPath, rearm.TokenPath, rearm.RevokePath,
	"/api/programmatic/v1/artifact/a1/rawdownload", "/x",
}

func TestTheTransportRefusesAnotherOriginOnItsOwn(t *testing.T) {
	for _, o := range transportOrigins {
		for _, target := range o.refused {
			for _, kind := range clientKinds {
				t.Run(o.address+" to "+target+", "+kind.name, func(t *testing.T) {
					h := &hosts{answer: ready}
					c, err := kind.build(o.address, rearm.WithHTTPClient(h.hc()))
					if err != nil {
						t.Fatal(err)
					}
					for _, path := range transportPaths {
						body := &closing{Reader: strings.NewReader("{}")}
						post, err := http.NewRequest(http.MethodPost, target+path, body)
						if err != nil {
							t.Fatal(err)
						}
						get, err := http.NewRequest(http.MethodGet, target+path, nil)
						if err != nil {
							t.Fatal(err)
						}
						for _, req := range []*http.Request{post, get} {
							_, err = rearm.TransportOf(c).RoundTrip(req)
							notFollowed(t, err, o.address, target)
						}
						if !body.closed {
							t.Errorf("%s: the body was left open", path)
						}
					}
					h.want(t)
				})
			}
		}
	}
}

func TestTheTransportTakesItsOriginAndTheStepToHTTPS(t *testing.T) {
	for _, o := range transportOrigins {
		for _, target := range o.taken {
			for _, kind := range clientKinds {
				t.Run(o.address+" to "+target+", "+kind.name, func(t *testing.T) {
					h := &hosts{answer: ready}
					c, err := kind.build(o.address, rearm.WithHTTPClient(h.hc()))
					if err != nil {
						t.Fatal(err)
					}
					for _, path := range []string{kind.graphQL, rearm.LegacyPath, "/x"} {
						req, err := http.NewRequest(http.MethodPost, target+path, strings.NewReader("{}"))
						if err != nil {
							t.Fatal(err)
						}
						resp, err := rearm.TransportOf(c).RoundTrip(req)
						if err != nil {
							t.Errorf("%s: %v", path, err)
							continue
						}
						_, _ = io.Copy(io.Discard, resp.Body)
						_ = resp.Body.Close()
						// the client's own token or CSRF request may be in front of it
						seen := h.seen()
						if want := "POST " + target + path; len(seen) == 0 || seen[len(seen)-1] != want {
							t.Errorf("requests %q, want %q last", seen, want)
						}
					}
				})
			}
		}
	}
}
