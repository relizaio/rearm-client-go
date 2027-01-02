package rearm_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	rearm "github.com/relizaio/rearm-client-go"
	"github.com/relizaio/rearm-client-go/sessiontest"
)

// The scripted server of the tests of the second try: a transport that answers from a script and
// keeps every request. Nothing touches the network, so the tests run on the simulated clock of
// testing/synctest: the waits are the real ones and cost no time.

const (
	wireURL  = "https://rearm.example.com"
	aQuery   = "query Q { __typename }"
	aChange  = "mutation M { change }"
	twice    = " (tried twice)"
	notAgain = " (not sent again after a server fault)"
)

// The kinds of request the script tells apart.
const (
	token    = "token"
	gql      = "graphql"
	legacy   = "legacy"
	csrf     = "csrf"
	schema   = "schema"
	download = "download"
	other    = "other"
)

type sent struct {
	kind   string
	n      int // the how-manieth of its kind, from 1
	at     time.Time
	method string
	header http.Header
	body   string
}

func (s sent) auth() string { return s.header.Get("Authorization") }

// isChange says whether the request carries the mutation of these tests, plain or in an upload.
func (s sent) isChange() bool { return strings.Contains(s.body, "mutation ") }

type answer struct {
	status int
	body   string
	header http.Header
	stream io.ReadCloser // in place of body
	after  time.Duration // how long the answer takes
	err    error         // of the transport, in place of an answer
}

type wire struct {
	script func(s sent) answer

	mu   sync.Mutex
	reqs []sent
}

func (w *wire) RoundTrip(req *http.Request) (*http.Response, error) {
	s := sent{kind: other, at: time.Now(), method: req.Method, header: req.Header.Clone()}
	if req.Body != nil {
		b, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		_ = req.Body.Close()
		s.body = string(b)
	}
	switch p := req.URL.Path; {
	case p == rearm.TokenPath:
		s.kind = token
	case p == rearm.ProgrammaticPath:
		s.kind = gql
	case p == rearm.LegacyPath:
		s.kind = legacy
	case p == rearm.SchemaPath:
		s.kind = schema
	case strings.HasSuffix(p, "/fetchCsrf"):
		s.kind = csrf
	case strings.Contains(p, "/artifact/"):
		s.kind = download
	}
	w.mu.Lock()
	s.n = 1
	for _, r := range w.reqs {
		if r.kind == s.kind {
			s.n++
		}
	}
	w.reqs = append(w.reqs, s)
	a := w.script(s)
	w.mu.Unlock()
	if a.after > 0 {
		select {
		case <-time.After(a.after):
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
	}
	if a.err != nil {
		return nil, a.err
	}
	resp := &http.Response{StatusCode: a.status, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, Header: a.header, Request: req,
		Body: a.stream, ContentLength: -1}
	if resp.Header == nil {
		resp.Header = http.Header{}
	}
	if resp.Body == nil {
		resp.Body = io.NopCloser(strings.NewReader(a.body))
	}
	return resp, nil
}

// of is every request of one kind, in order.
func (w *wire) of(kind string) []sent {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []sent
	for _, r := range w.reqs {
		if r.kind == kind {
			out = append(out, r)
		}
	}
	return out
}

// changes counts how often a mutation or an upload arrived.
func (w *wire) changes() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := 0
	for _, r := range w.reqs {
		if r.isChange() {
			n++
		}
	}
	return n
}

func (w *wire) total() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.reqs)
}

func (w *wire) want(t *testing.T, counts map[string]int) {
	t.Helper()
	sum := 0
	for kind, want := range counts {
		if got := len(w.of(kind)); got != want {
			t.Errorf("%d %s requests, want %d", got, kind, want)
		}
		sum += want
	}
	if w.total() != sum {
		t.Errorf("%d requests in all, want %d", w.total(), sum)
	}
}

func (w *wire) hc() *http.Client { return &http.Client{Transport: w, Timeout: 60 * time.Second} }

func status(code int) answer { return answer{status: code} }

// good is the server's good answer to a request.
func good(s sent) answer {
	switch s.kind {
	case token:
		return answer{status: 200, body: fmt.Sprintf(`{"access_token":"at%d","refresh_token":"rt%d","expires_in":3600}`, s.n, s.n)}
	case csrf:
		h := http.Header{}
		h.Add("Set-Cookie", "JSESSIONID=j1")
		h.Add("Set-Cookie", "XSRF-TOKEN=x1")
		return answer{status: 200, header: h}
	case download:
		return answer{status: 200, body: "the stored bytes"}
	case schema:
		return answer{status: 404}
	}
	return answer{status: 200, body: `{"data":{"ok":true}}`}
}

// inOrder answers the requests of each kind with its list, then with the good answer.
func inOrder(lists map[string][]answer) func(sent) answer {
	return func(s sent) answer {
		if l := lists[s.kind]; s.n <= len(l) {
			if a := l[s.n-1]; a.status != 200 || a.body != "" || a.err != nil {
				return a
			}
			a := good(s)
			a.after = l[s.n-1].after
			return a
		}
		return good(s)
	}
}

// ok is a good answer inside a list of inOrder.
var ok = answer{status: 200}

var errWire = errors.New("the wire broke")

// setup is one kind of client.
type setup struct {
	name  string
	store bool
}

const (
	keyKind      = "key"
	sessionKind  = "session"
	identityKind = "identity"
)

// fourSetups are the clients that renew one call after the other.
var fourSetups = []setup{{keyKind, false}, {keyKind, true}, {sessionKind, false}, {sessionKind, true}}

func (s setup) String() string {
	if s.store {
		return s.name + " with a store"
	}
	return s.name
}

// client builds a client on w. held gives it a token ("held") for an hour.
func (s setup) client(t testing.TB, w http.RoundTripper, held bool, opts ...rearm.Option) *rearm.Client {
	t.Helper()
	opts = append([]rearm.Option{rearm.WithHTTPClient(&http.Client{Transport: w, Timeout: 60 * time.Second})}, opts...)
	set := rearm.SessionTokens{RefreshToken: "rt0"}
	if held {
		set.AccessToken, set.AccessTokenExpiry = "held", time.Now().Add(time.Hour)
	}
	var c *rearm.Client
	var err error
	switch s.name {
	case keyKind:
		if s.store {
			opts = append(opts, rearm.WithTokenStore(sessiontest.NewMemoryTokenStore(set)))
		}
		if c, err = rearm.New(wireURL, "id", "secret", opts...); err == nil && held {
			rearm.SetBearer(c, "held", time.Now().Add(time.Hour))
		}
	case sessionKind:
		if s.store {
			opts = append(opts, rearm.WithSessionStore(sessiontest.NewMemoryStore(set)))
		}
		c, err = rearm.NewWithSession(wireURL, "rt0", set, nil, opts...)
	case identityKind:
		n := 0
		c, err = rearm.NewWithAssertion(wireURL, "", func(context.Context) (string, error) { n++; return fmt.Sprintf("jwt%d", n), nil }, opts...)
		if err == nil && held {
			rearm.SetBearer(c, "held", time.Now().Add(time.Hour))
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// operation is one way to make a call.
type operation struct {
	name string
	run  func(ctx context.Context, c *rearm.Client) error
}

var (
	rawQuery = operation{"Raw query", func(ctx context.Context, c *rearm.Client) error {
		_, err := rearm.Raw(ctx, c, "Q", aQuery, nil)
		return err
	}}
	typedQuery = operation{"typed query", func(ctx context.Context, c *rearm.Client) error {
		_, err := rearm.AgentBoardsProgrammatic(ctx, c)
		return err
	}}
	rawChange = operation{"Raw mutation", func(ctx context.Context, c *rearm.Client) error {
		_, err := rearm.Raw(ctx, c, "M", aChange, nil)
		return err
	}}
	typedChange = operation{"typed mutation", func(ctx context.Context, c *rearm.Client) error {
		_, err := rearm.SessionCloseProgrammatic(ctx, c, "s1")
		return err
	}}
	upload = operation{"upload", func(ctx context.Context, c *rearm.Client) error {
		_, err := rearm.UploadMultipart(ctx, c, "M", aChange, map[string]any{},
			[]rearm.FilePart{{Filename: "a.bin", Content: strings.NewReader("abc"), VariablePath: "variables.file"}})
		return err
	}}
	// packedUpload is large enough to go compressed when the server's schema allows it
	packedUpload = operation{"compressed upload", func(ctx context.Context, c *rearm.Client) error {
		_, err := rearm.UploadMultipart(ctx, c, "M", aChange, map[string]any{"a": map[string]any{"file": nil}},
			[]rearm.FilePart{{Filename: "a.json", Content: bytes.NewReader(bytes.Repeat([]byte("a"), rearm.UploadCompressionThreshold)), VariablePath: "variables.a.file"}})
		return err
	}}
	changes = []operation{rawChange, typedChange, upload}
)

const packingSchema = "input ArtifactInput {\n  fileCompression: UploadCompression\n}\nenum UploadCompression {\n  NONE\n  GZIP\n}\n"

// fieldUnknown is what a server without compressed uploads answers to one.
const fieldUnknown = `{"errors":[{"message":"field 'fileCompression' is unknown","extensions":{"classification":"ValidationError"}}]}`

// bubble runs f as a subtest on the simulated clock.
func bubble(t *testing.T, name string, f func(t *testing.T)) {
	t.Helper()
	t.Run(name, func(t *testing.T) { synctest.Test(t, f) })
}

// endsWith checks the end of an error's text; net/http puts the method and the URL in front.
func endsWith(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil || !strings.HasSuffix(err.Error(), want) {
		t.Errorf("error %v, want it to end with %q", err, want)
		return
	}
	for _, note := range []string{"tried twice", "not sent again", "not retried"} {
		if strings.Count(err.Error(), note) != strings.Count(want, note) {
			t.Errorf("error %q has the note %q more often than %q", err, note, want)
		}
	}
}

func noError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Errorf("the call failed: %v", err)
	}
}

// noDelay takes the random part out of the wait.
func noDelay(t *testing.T) { t.Cleanup(rearm.SetSecondTry(time.Second, 0)) }

// sameQuery checks that two requests carried the same document and variables.
func sameQuery(t *testing.T, a, b sent) {
	t.Helper()
	if a.body != b.body || !json.Valid([]byte(a.body)) {
		t.Errorf("the second try sent %q, the first %q", b.body, a.body)
	}
}
