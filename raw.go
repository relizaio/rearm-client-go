package rearm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Raw sends an operation and returns the server's `data` member untouched, so callers that print
// or forward JSON keep the exact shape the server produced (the typed functions normalise nulls
// and field order). Query documents are the generated *_Operation constants, so no caller has to
// carry GraphQL text.
func Raw(ctx context.Context, c *Client, opName, query string, variables any) (json.RawMessage, error) {
	ctx = c.beginCall(ctx, false)
	body, err := json.Marshal(map[string]any{"operationName": opName, "query": query, "variables": variables})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	return c.exchange(req)
}

// GraphQLError is one entry of a GraphQL `errors` array.
type GraphQLError struct {
	Message    string         `json:"message"`
	Path       []any          `json:"path,omitempty"`
	Extensions map[string]any `json:"extensions,omitempty"`
}

// ErrorClassification is the `extensions.classification` of a GraphQL error, as graphql-java
// servers set it.
type ErrorClassification string

// Classifications a caller compares against.
const (
	// ClassificationBadFaithIntrospection: the request exceeded the server's good-faith
	// introspection limit (for example __type or __Type.fields selected more than once).
	ClassificationBadFaithIntrospection ErrorClassification = "BadFaithIntrospection"
	// ClassificationIntrospectionDisabled: the server does not answer introspection at all.
	ClassificationIntrospectionDisabled ErrorClassification = "IntrospectionDisabled"
	// ClassificationValidationError: the request failed validation against the server's schema.
	ClassificationValidationError ErrorClassification = "ValidationError"
)

// Classification returns `extensions.classification` when it is a string, else "".
func (e GraphQLError) Classification() ErrorClassification {
	if s, ok := e.Extensions["classification"].(string); ok {
		return ErrorClassification(s)
	}
	return ""
}

// GraphQLErrors is the whole array, returned as the error of Raw / UploadMultipart.
type GraphQLErrors []GraphQLError

func (e GraphQLErrors) Error() string {
	msgs := make([]string, 0, len(e))
	for _, x := range e {
		msgs = append(msgs, x.Message)
	}
	return "rearm: " + strings.Join(msgs, "; ")
}

// maxResponseBytes is the largest answer exchange reads. The largest answers are merged release
// SBOMs (releaseSbomExportProgrammatic): the server serves a document it read from rebom under a
// 64 MiB limit (rearm-saas RebomService.REBOM_RESPONSE_LIMIT, task SCORE-19), and the answer
// carries it as a JSON string, where escaping can double it (every quote and backslash of a JSON
// document gains a backslash), plus the envelope and any support metadata the server adds. Four
// times the server's limit holds all of that with room, and still bounds what a misbehaving server
// can make the client buffer (task SCORE-24).
const maxResponseBytes = 4 * (64 << 20)

// ErrResponseTooLarge is the error of an answer longer than the client reads: it is refused whole,
// never parsed truncated (which read as a malformed response).
var ErrResponseTooLarge = errors.New("rearm: response too large")

// readResponse reads the whole answer, or refuses one over maxResponseBytes.
func readResponse(resp *http.Response) ([]byte, error) {
	if resp.ContentLength > maxResponseBytes {
		return nil, responseTooLarge()
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxResponseBytes {
		return nil, responseTooLarge()
	}
	return raw, nil
}

func responseTooLarge() error {
	return fmt.Errorf("%w: the answer is over %d MiB, the most this client reads", ErrResponseTooLarge, maxResponseBytes>>20)
}

// StatusError is the error of an answer with an HTTP error status (>= 400) that carried no GraphQL
// errors: a page from an ingress, or a JSON body without an `errors` member. Match it with
// errors.As. An answer with GraphQL errors is GraphQLErrors whatever its status.
type StatusError struct {
	StatusCode int
	// Body is the start of a body that was not JSON (at most 200 bytes, trimmed); "" otherwise.
	Body string
	// RequestBytes is the length of the request body that was sent, as net/http knew it; 0 when
	// there was none, -1 when unknown.
	RequestBytes int64
	// Message and Code are the string members `message` and `code` of a JSON object body; "" when
	// the body was not a JSON object or the member is absent or not a string. A refusal of a
	// compressed upload carries both; Code tells the refusals apart.
	Message string
	Code    string
	// RetryAfter is the delay of a Retry-After header given in seconds (0 when absent or not a
	// non-negative integer); an HTTP-date form is read as absent.
	RetryAfter time.Duration
	// bodyNotJSON selects the text of Error: the non-JSON answer appends Body, even when empty.
	bodyNotJSON bool
	// note is what Error says after the status: that the request was tried twice, or why not
	note string
}

func (e *StatusError) Error() string {
	if e.bodyNotJSON {
		return fmt.Sprintf("rearm: request failed with status %d%s: %s", e.StatusCode, e.note, e.Body)
	}
	return fmt.Sprintf("rearm: request failed with status %d%s", e.StatusCode, e.note)
}

// requestBytes is the length of the body req sends: 0 for no body, -1 for a body of unknown length
// (net/http reads a ContentLength of 0 with a body as unknown on a client request).
func requestBytes(req *http.Request) int64 {
	if req.Body == nil || req.Body == http.NoBody {
		return 0
	}
	if req.ContentLength > 0 {
		return req.ContentLength
	}
	return -1
}

// exchange runs the request through the authenticated HTTP client and splits data from errors.
func (c *Client) exchange(req *http.Request) (json.RawMessage, error) {
	req.Header.Set("Accept", "application/json")
	sent := requestBytes(req)
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := readResponse(resp)
	if err != nil {
		return nil, err
	}
	var env struct {
		Data   json.RawMessage `json:"data"`
		Errors GraphQLErrors   `json:"errors"`
	}
	if jerr := json.Unmarshal(raw, &env); jerr != nil {
		if resp.StatusCode >= 400 {
			return nil, &StatusError{StatusCode: resp.StatusCode, Body: strings.TrimSpace(string(raw[:min(len(raw), 200)])), RequestBytes: sent, RetryAfter: retryAfterOf(resp.Header), bodyNotJSON: true, note: noteOf(req.Context())}
		}
		return nil, fmt.Errorf("rearm: malformed response: %w", jerr)
	}
	if len(env.Errors) > 0 {
		return env.Data, env.Errors
	}
	if resp.StatusCode >= 400 {
		se := &StatusError{StatusCode: resp.StatusCode, RequestBytes: sent, RetryAfter: retryAfterOf(resp.Header), note: noteOf(req.Context())}
		se.Message, se.Code = refusalOf(raw)
		return nil, se
	}
	return env.Data, nil
}

// retryAfterOf reads a Retry-After header given in seconds; 0 when it is absent, an HTTP-date or not
// a non-negative integer.
func retryAfterOf(h http.Header) time.Duration {
	v := strings.TrimSpace(h.Get("Retry-After"))
	if v == "" {
		return 0
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 || n > math.MaxInt64/int64(time.Second) {
		return 0
	}
	return time.Duration(n) * time.Second
}

// refusalOf reads the string members message and code of a JSON object body.
func refusalOf(raw []byte) (message, code string) {
	var body map[string]any
	if json.Unmarshal(raw, &body) != nil {
		return "", ""
	}
	message, _ = body["message"].(string)
	code, _ = body["code"].(string)
	return message, code
}
