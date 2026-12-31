// Package rearm is the Go client for the ReARM GraphQL API. It is generated from the
// ReARM schema with genqlient (see generated.go) and shared by the ReARM CLI and the
// Terraform provider. Only API-key authentication is supported: browser sessions are
// out of scope.
package rearm

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Khan/genqlient/graphql"
)

// Version is stamped by the build; consumers may override the user agent with WithUserAgent.
var Version = "dev"

// ProgrammaticPath is the API-key GraphQL endpoint: stateless, no CSRF token, only the
// operations declared in the programmatic schema. Older servers do not have it; see LegacyPath.
const ProgrammaticPath = "/api/programmatic/graphql"

// LegacyPath is the original endpoint shared with the browser UI. Reaching it with an API key
// requires the CSRF session handshake, which the client performs when it falls back here.
const LegacyPath = "/graphql"

// TokenPath is the OAuth 2.0 token endpoint where an API key is exchanged for a short-lived
// bearer access token (grant_type=client_credentials, key id and secret as HTTP Basic). The
// client prefers this over presenting the key secret on every request; servers without it
// (404) are used with Basic directly.
const TokenPath = "/api/programmatic/token"

// Client wraps a genqlient graphql.Client with ReARM API-key auth.
type Client struct {
	graphql.Client
	endpoint  string
	http      *http.Client
	transport *authTransport
	root      string
	upload    *uploadState
}

// NewGraphQLClient exposes the underlying constructor for advanced callers.
func NewGraphQLClient(endpoint string, hc *http.Client) graphql.Client {
	return graphql.NewClient(endpoint, hc)
}

// Option customises a Client.
type Option func(*options)

type options struct {
	httpClient *http.Client
	userAgent  string
	legacy     bool
	noExchange bool
	store      SessionStore
	tokenStore TokenStore
	noRetry    bool // WithoutRetry (retry.go)
	// uploadCompression and uploadObserver steer UploadMultipart (upload_compression.go)
	uploadCompression uploadCompressionMode
	uploadObserver    func(UploadReport)
}

// WithHTTPClient sets the underlying HTTP client. Its Timeout and its Transport are used (proxies,
// TLS), nothing else of it: the client has its own rule for redirects (see RedirectError). A Transport
// that follows redirects itself is not under that rule.
func WithHTTPClient(h *http.Client) Option { return func(o *options) { o.httpClient = h } }

// WithUserAgent sets the User-Agent header sent with every request.
func WithUserAgent(ua string) Option { return func(o *options) { o.userAgent = ua } }

// WithoutTokenExchange keeps presenting the API key secret as Basic on every request instead of
// exchanging it for an access token. Only for pinning behaviour against an old server; the
// exchange is preferred and the direct form is deprecated server-side.
func WithoutTokenExchange() Option { return func(o *options) { o.noExchange = true } }

// WithLegacyEndpoint forces the shared /graphql endpoint (with the CSRF handshake) instead of
// the programmatic endpoint. Only needed to pin behaviour against an old server; by default
// the client tries the programmatic endpoint and falls back on its own when it is absent.
func WithLegacyEndpoint() Option { return func(o *options) { o.legacy = true } }

// New returns a client for the ReARM instance at baseURL (scheme and host, e.g.
// https://app.rearmhq.com) authenticating with an API key pair.
func New(baseURL, apiKeyID, apiKey string, opts ...Option) (*Client, error) {
	if strings.TrimSpace(baseURL) == "" {
		return nil, fmt.Errorf("rearm: base URL is required")
	}
	if apiKeyID == "" || apiKey == "" {
		return nil, fmt.Errorf("rearm: API key id and secret are required")
	}
	o := &options{userAgent: "rearm-client-go/" + Version}
	for _, opt := range opts {
		opt(o)
	}
	base := o.httpClient
	if base == nil {
		base = &http.Client{Timeout: 60 * time.Second}
	}
	root := strings.TrimRight(baseURL, "/")
	if !strings.HasPrefix(root, "http://") && !strings.HasPrefix(root, "https://") {
		root = "https://" + root
	}
	auth := "Basic " + base64.StdEncoding.EncodeToString([]byte(apiKeyID+":"+apiKey))
	t := &authTransport{next: transportOf(base), home: homeOf(root), auth: auth, userAgent: o.userAgent,
		csrfURL: root + "/api/manual/v1/fetchCsrf", legacyURL: root + LegacyPath, legacy: o.legacy,
		tokenURL: root + TokenPath, exchange: !o.legacy && !o.noExchange, tokenStore: o.tokenStore,
		renewing: make(chan struct{}, 1), noRetry: o.noRetry}
	hc := newHTTPClient(base, t)
	endpoint := root + ProgrammaticPath
	if o.legacy {
		endpoint = root + LegacyPath
	}
	return &Client{Client: callClient{graphql.NewClient(endpoint, hc), t}, endpoint: endpoint, http: hc, transport: t, root: root, upload: newUploadState(o)}, nil
}

// Endpoint is the GraphQL URL the client talks to.
func (c *Client) Endpoint() string { return c.endpoint }

func transportOf(h *http.Client) http.RoundTripper {
	if h.Transport != nil {
		return h.Transport
	}
	return http.DefaultTransport
}

// authTransport adds the API key. On the programmatic endpoint that is all a request needs.
// When the server is older and has no programmatic endpoint (404), or when the legacy
// endpoint is forced, the transport switches to /graphql and performs the CSRF session
// handshake that endpoint requires even for key-authenticated calls: a session cookie plus
// an XSRF token from fetchCsrf, sent back as Cookie and X-XSRF-TOKEN (the same handshake the
// ReARM CLI performs). The session is fetched lazily and refreshed once on 401 or 403.
type authTransport struct {
	next      http.RoundTripper
	home      *url.URL // the client's base URL; requests to another origin are refused
	auth      string
	userAgent string
	csrfURL   string
	legacyURL string
	tokenURL  string

	mu        sync.Mutex
	legacy    bool
	exchange  bool      // try the token endpoint; cleared for good when the server has none
	bearer    string    // current access token
	bearerExp time.Time // when to fetch a new one (a minute before the server's expiry)
	session   *csrfSession
	// browser-login session mode: no Basic credential, tokens come from the refresh token (none
	// when the session ends inside its first token)
	sessionMode    bool
	refreshToken   string
	revokeURL      string
	sessionExp     time.Time
	sessionHardExp time.Time
	persist        func(SessionTokens)
	// store is shared with the other processes of one login (WithSessionStore); renewing holds the
	// client's one renewal slot, so its goroutines never refresh (or, for a key client, exchange)
	// side by side
	store    SessionStore
	renewing chan struct{}
	// tokenStore is shared with the other processes of one API key (WithTokenStore)
	tokenStore TokenStore
	// assertion mode: no Basic credential, tokens come from a fresh identity token each time
	assertion AssertionSource
	clientID  string
	identity  Identity
	// noRetry switches the second try off; tries counts the second tries of all calls, each when it
	// is over (retry.go)
	noRetry bool
	tries   atomic.Int64
}

type csrfSession struct {
	jsessionID string
	xsrfToken  string
}

func (t *authTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := checkOrigin(t.home, req.URL); err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	// GraphQL requests carry a body; keep a copy so the request can be replayed after a refresh.
	var body []byte
	if req.Body != nil {
		b, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		_ = req.Body.Close()
		body = b
	}
	if !t.isLegacy() {
		if err := t.ensureToken(req.Context()); err != nil {
			return nil, err
		}
		resp, sent, err := t.sendTwice(req, body, nil)
		if err != nil {
			return nil, err
		}
		if t.sessionMode && resp.StatusCode == http.StatusUnauthorized {
			// The server binds a session's access tokens to its current refresh token, so a refresh by
			// another process (or the token's real expiry) kills this one before its planned end. Renew
			// (adopt the store's newer set, else refresh) and send once more; that answer stands, 401
			// included. What the body says does not matter: an ingress replaces the JSON invalid_token with a page.
			keepRefusal(resp)
			spendForRenewal(req, body)
			if err := t.renew(req.Context(), time.Now(), sent); err != nil {
				return nil, err
			}
			if refusedForGood(req, body) {
				return resp, nil
			}
			return t.send(req, body, nil)
		}
		if sent != "" && !t.sessionMode && t.assertion == nil && resp.StatusCode == http.StatusUnauthorized {
			// A key client's bearer was refused: the secret it came from was retired or regenerated, the
			// key deactivated, or a token adopted from a TokenStore died before its stored expiry. Exchange
			// once more (or adopt the replacement another process stored) and send once more; that answer
			// stands, 401 included, so this never loops. The body does not matter, as above.
			keepRefusal(resp)
			spendForRenewal(req, body)
			if err := t.renewKey(req.Context(), time.Now(), sent); err != nil {
				return nil, err
			}
			if refusedForGood(req, body) {
				return resp, nil
			}
			return t.send(req, body, nil)
		}
		if !t.programmaticAbsent(resp.StatusCode) {
			return resp, nil
		}
		// a 404 shows that nobody handled the request; a 401 or 403 does not
		if resp.StatusCode != http.StatusNotFound && refusedForGood(req, body) {
			return resp, nil
		}
		// no programmatic endpoint on this server: fall back to /graphql with the handshake, for good
		_ = resp.Body.Close()
		t.setLegacy()
	}
	sess, err := t.sessionFor(req.Context(), false)
	if err != nil {
		return nil, err
	}
	resp, err := t.send(req, body, sess)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		if refusedForGood(req, body) {
			return resp, nil
		}
		_ = resp.Body.Close()
		sess, err = t.sessionFor(req.Context(), true)
		if err != nil {
			return nil, err
		}
		return t.send(req, body, sess)
	}
	return resp, nil
}

// keepRefusal reads the body of a refused answer and closes it, and leaves what it read (the first
// MiB) in the answer, which may still be the one the caller gets.
func keepRefusal(resp *http.Response) {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(raw))
	resp.ContentLength = int64(len(raw))
}

func (t *authTransport) isLegacy() bool { t.mu.Lock(); defer t.mu.Unlock(); return t.legacy }

// programmaticAbsent reads a first answer from the programmatic endpoint as "this server does not
// have it": a 404, or a 401/403, and in both cases only while the request went out as a Basic
// credential. Servers older than the programmatic chain answer any unknown path from their browser
// security chain with 401 or 404, and neither status is a verdict on the key while the key was
// presented as Basic; if the key really is wrong the legacy endpoint refuses it too and that error
// is the one returned.
//
// A token changes the reading of both. This server minted it, so its programmatic chain exists and
// a later 404 is a routing problem -- an edge rule, a rewrite, a missing route -- not an old server.
// Downgrading then would replay the call on /graphql, which authenticates by CSRF handshake and
// carries no token at all, and the routing fault would surface as an authorization error instead.
// So a refused or missing answer to a token-bearing request is returned as it stands.
func (t *authTransport) programmaticAbsent(status int) bool {
	switch status {
	case http.StatusNotFound, http.StatusUnauthorized, http.StatusForbidden:
		return t.currentBearer() == "" && !t.sessionMode && t.assertion == nil
	}
	return false
}

func (t *authTransport) currentBearer() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.bearer
}

// ensureToken exchanges the API key for an access token when the client has none or it is
// about to expire. A 404 from the token endpoint means an older server: the exchange is
// switched off and the key is presented as Basic from then on.
func (t *authTransport) ensureToken(ctx context.Context) error {
	t.mu.Lock()
	need := t.exchange && (t.bearer == "" || time.Now().After(t.bearerExp))
	t.mu.Unlock()
	if !need {
		return nil
	}
	if t.sessionMode {
		return t.ensureSessionToken(ctx, time.Now())
	}
	if t.assertion != nil {
		return t.exchangeAssertion(ctx)
	}
	return t.renewKey(ctx, time.Now(), "")
}

// keyExchange is how one exchange of the API key ended.
type keyExchange int

const (
	keyIssued  keyExchange = iota // a token was issued and is now the client's bearer
	keyAbsent                     // no token endpoint here (404 or a bodyless 4xx): Basic from now on
	keyRefused                    // the token endpoint refused the key with an RFC 6749 error body
	keyFailed                     // transport error, malformed answer or another status
)

// tokenRequest builds the POST of one grant to the token endpoint, without a credential in a header.
func (t *authTransport) tokenRequest(ctx context.Context, form url.Values) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", t.userAgent)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	return req, nil
}

// exchangeKey trades the API key for an access token (grant_type=client_credentials, the key as
// Basic) and keeps it as the client's bearer.
func (t *authTransport) exchangeKey(ctx context.Context) (keyExchange, error) {
	resp, err := sendRenewal(ctx, func(int) bool { return true }, func() (*http.Response, error) {
		req, err := t.tokenRequest(ctx, url.Values{"grant_type": {"client_credentials"}})
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", t.auth)
		return t.next.RoundTrip(req)
	})
	if err != nil {
		return keyFailed, fmt.Errorf("rearm: token exchange: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	t.mu.Lock()
	defer t.mu.Unlock()
	switch resp.StatusCode {
	case http.StatusOK:
		var tok struct {
			AccessToken string `json:"access_token"`
			TokenType   string `json:"token_type"`
			ExpiresIn   int64  `json:"expires_in"`
		}
		if err := json.Unmarshal(raw, &tok); err != nil || tok.AccessToken == "" {
			return keyFailed, fmt.Errorf("rearm: token exchange: malformed token response")
		}
		t.bearer = tok.AccessToken
		ttl := time.Duration(tok.ExpiresIn) * time.Second
		if ttl <= 2*time.Minute {
			ttl = 3 * time.Minute
		}
		t.bearerExp = time.Now().Add(ttl - time.Minute)
		return keyIssued, nil
	case http.StatusNotFound:
		t.exchange = false // older server without the token endpoint: keep using Basic
		return keyAbsent, nil
	default:
		if err := t.redirectAnswer(resp); err != nil {
			return keyFailed, err
		}
		var e struct {
			Error       string `json:"error"`
			Description string `json:"error_description"`
		}
		_ = json.Unmarshal(raw, &e)
		if e.Error != "" && !statusFailure(resp.StatusCode) {
			// the token endpoint itself refused the key (RFC 6749 error body)
			return keyRefused, fmt.Errorf("rearm: token exchange failed: %s: %s", e.Error, e.Description)
		}
		if resp.StatusCode >= 400 && resp.StatusCode < 500 && e.Error == "" {
			// No OAuth error body: a server older than the token endpoint answers the unknown path
			// from its browser security chain with 401, and some ingresses replace 4xx bodies with a
			// text page. Neither is a verdict on the key, so present it as Basic; the endpoint
			// fallback in RoundTrip settles the rest, and a wrong key still fails there.
			t.exchange = false
			return keyAbsent, nil
		}
		return keyFailed, fmt.Errorf("rearm: token exchange failed with status %d%s", resp.StatusCode, noteOf(ctx))
	}
}

func (t *authTransport) setLegacy() { t.mu.Lock(); defer t.mu.Unlock(); t.legacy = true }

func (t *authTransport) send(req *http.Request, body []byte, sess *csrfSession) (*http.Response, error) {
	resp, _, err := t.sendTwice(req, body, sess)
	return resp, err
}

// sendTwice is sendWithBearer with a second try after a brief server fault, when the request may be
// repeated (retry.go). The bearer it returns is the one of the last send.
func (t *authTransport) sendTwice(req *http.Request, body []byte, sess *csrfSession) (resp *http.Response, sent string, err error) {
	resp, err = tryTwice(req.Context(), func(int) bool { return mayRepeat(req, body) }, func() (r *http.Response, err error) {
		r, sent, err = t.sendWithBearer(req, body, sess)
		return r, err
	})
	return resp, sent, err
}

// sendWithBearer sends the request once and returns the bearer it carried ("" when it went out with
// the key as Basic, or with no credential).
func (t *authTransport) sendWithBearer(req *http.Request, body []byte, sess *csrfSession) (*http.Response, string, error) {
	r := req.Clone(req.Context())
	if t.isLegacy() && strings.HasSuffix(r.URL.Path, ProgrammaticPath) {
		u, err := url.Parse(t.legacyURL)
		if err != nil {
			return nil, "", err
		}
		r.URL = u
		r.Host = u.Host
	}
	if body != nil {
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
		r.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
	}
	// The access token is honoured on the programmatic GraphQL endpoint only; REST paths such as
	// the artifact download live on the browser chain, which takes the key as Basic. A session
	// client has no Basic credential and sends its bearer everywhere.
	graphQL := strings.HasSuffix(r.URL.Path, ProgrammaticPath) || strings.HasSuffix(r.URL.Path, LegacyPath)
	sent := ""
	if b := t.currentBearer(); b != "" && (t.sessionMode || t.assertion != nil || (graphQL && !t.isLegacy())) {
		r.Header.Set("Authorization", "Bearer "+b)
		sent = b
	} else if t.auth != "" {
		r.Header.Set("Authorization", t.auth)
	}
	r.Header.Set("User-Agent", t.userAgent)
	r.Header.Set("Accept", "application/json")
	if sess != nil {
		r.Header.Set("X-XSRF-TOKEN", sess.xsrfToken)
		r.Header.Set("Cookie", "JSESSIONID="+sess.jsessionID+"; XSRF-TOKEN="+sess.xsrfToken)
	}
	resp, err := t.next.RoundTrip(r)
	return resp, sent, err
}

// sessionFor returns the cached CSRF session, fetching it on first use or when refresh is set.
func (t *authTransport) sessionFor(ctx context.Context, refresh bool) (*csrfSession, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.session != nil && !refresh {
		return t.session, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.csrfURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", t.userAgent)
	req.Header.Set("Accept", "application/json")
	resp, err := t.next.RoundTrip(req)
	if err != nil {
		return nil, fmt.Errorf("rearm: csrf handshake: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	sess := &csrfSession{}
	for _, c := range resp.Cookies() {
		switch c.Name {
		case "JSESSIONID":
			sess.jsessionID = c.Value
		case "XSRF-TOKEN":
			sess.xsrfToken = c.Value
		}
	}
	if sess.xsrfToken == "" {
		if err := t.redirectAnswer(resp); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("rearm: csrf handshake: no XSRF-TOKEN cookie from %s (status %d)", t.csrfURL, resp.StatusCode)
	}
	t.session = sess
	return sess, nil
}
