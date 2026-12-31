package rearm

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
)

// Redirects. The client follows a redirect within one origin, which is the scheme, the host and the
// port of an address. Redirects to another origin are refused, with one exception: from http to https
// on the same host, both on their default ports. A client's token requests, its CSRF request and Revoke
// follow no redirect at all.

// maxRedirects is the limit net/http has for a client without a CheckRedirect.
const maxRedirects = 10

// RedirectError is the error of a redirect that is not followed. The rule: a redirect is followed within
// one origin (scheme, host and port), and from http to https on the same host when both use their
// default ports. Match it with errors.As.
type RedirectError struct {
	// Origin is what answered with the redirect: scheme, host and port, e.g. https://rearm.example.com.
	Origin string
	// Target is where the redirect points, in the same form. The rest of that address is left out.
	Target string
}

func (e *RedirectError) Error() string {
	return fmt.Sprintf("rearm: %s redirects to %s, and this redirect is not followed; check the configured ReARM address", e.Origin, e.Target)
}

// origin is an address as far as redirects are concerned, in the form that is compared.
type origin struct{ scheme, host, port string }

func originOf(u *url.URL) origin {
	o := origin{scheme: u.Scheme, host: lowerASCII(u.Hostname()), port: u.Port()}
	if o.port == "" {
		switch o.scheme {
		case "http":
			o.port = "80"
		case "https":
			o.port = "443"
		}
	}
	return o
}

// lowerASCII leaves every other byte alone: strings.ToLower turns some letters into an ASCII letter, and
// writes one character for all bytes that are not UTF-8; the name with that character is another host.
func lowerASCII(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}

// originText is the origin of u for a message. URL.String escapes what is not ASCII.
func originText(u *url.URL) string { return (&url.URL{Scheme: u.Scheme, Host: u.Host}).String() }

func newRedirectError(from, to *url.URL) *RedirectError {
	return &RedirectError{Origin: originText(from), Target: originText(to)}
}

// checkOrigin refuses a step from one address to another that leaves the origin.
func checkOrigin(from, to *url.URL) error {
	f, t := originOf(from), originOf(to)
	upgrade := f.host == t.host && f.scheme == "http" && f.port == "80" && t.scheme == "https" && t.port == "443"
	if f == t || upgrade {
		return nil
	}
	return newRedirectError(from, to)
}

// checkRedirect is the CheckRedirect of every http.Client that sends a client's calls. Each step is
// checked against the one before it, so a chain never leaves the origin of the first request, and after
// the step to https it has none back to http.
func checkRedirect(req *http.Request, via []*http.Request) error {
	if err := checkOrigin(via[len(via)-1].URL, req.URL); err != nil {
		return err
	}
	if len(via) >= maxRedirects {
		return fmt.Errorf("stopped after %d redirects", maxRedirects)
	}
	return nil
}

// newHTTPClient is the http.Client of a client's calls. Of base it has the Timeout.
func newHTTPClient(base *http.Client, t *authTransport) *http.Client {
	return &http.Client{Timeout: base.Timeout, Transport: locationReader{t}, CheckRedirect: checkRedirect}
}

// locationReader reads the Location of a redirect before net/http does, so that the error of one that
// cannot be read is ours and leaves the text of it out.
type locationReader struct{ next http.RoundTripper }

func (l locationReader) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := l.next.RoundTrip(req)
	if err != nil || !isRedirect(resp.StatusCode) {
		return resp, err
	}
	if _, err := req.URL.Parse(resp.Header.Get("Location")); err != nil {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("rearm: %s answered with status %d and a Location that cannot be read", originText(req.URL), resp.StatusCode)
	}
	return resp, nil
}

// isRedirect says whether net/http follows an answer with this status.
func isRedirect(status int) bool {
	switch status {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	}
	return false
}

// withRedirectRule is hc with the rule in front of its own CheckRedirect; hc stays as it is.
func withRedirectRule(hc *http.Client) *http.Client {
	c := *hc
	c.Transport = locationReader{transportOf(hc)}
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if err := checkRedirect(req, via); err != nil || hc.CheckRedirect == nil {
			return err
		}
		return hc.CheckRedirect(req, via)
	}
	return &c
}

// refusalOnly returns a refused redirect without the text net/http puts in front of it, which has the
// whole address of the target. Any other error stays as it is.
func refusalOnly(err error) error {
	var re *RedirectError
	if errors.As(err, &re) {
		return re
	}
	return err
}

// redirectAnswer is the error of an answer that redirects to another origin, https on the same host
// included, and nil for every other answer. It is for the requests that follow no redirect.
func (t *authTransport) redirectAnswer(resp *http.Response) error {
	if !isRedirect(resp.StatusCode) {
		return nil
	}
	to, err := t.home.Parse(resp.Header.Get("Location"))
	if err != nil || originOf(to) == originOf(t.home) {
		return nil
	}
	return newRedirectError(t.home, to)
}

// homeOf is the address a client was built for. With one that does not parse no request can be built,
// and the call says why.
func homeOf(root string) *url.URL {
	u, err := url.Parse(root)
	if err != nil {
		return &url.URL{}
	}
	return u
}

// do sends a request of the client.
func (c *Client) do(req *http.Request) (*http.Response, error) {
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, refusalOnly(err)
	}
	return resp, nil
}
