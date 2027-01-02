package rearm_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	rearm "github.com/relizaio/rearm-client-go"
)

// The main sync of the property branch (task CPROP-56): StatusError carries both the note of the
// second try and the Retry-After seconds, at both places it is made (a JSON body and a body that is
// not JSON), and the property writes of the branch are mutations, which a brief server fault never
// sends again.

var (
	batchRaw = operation{"Raw SetRepositoryPropertiesBatch", func(ctx context.Context, c *rearm.Client) error {
		_, err := rearm.Raw(ctx, c, "SetRepositoryPropertiesBatch", rearm.SetRepositoryPropertiesBatch_Operation,
			map[string]any{"batch": aBatch()})
		return err
	}}
	batchTyped = operation{"typed SetRepositoryPropertiesBatch", func(ctx context.Context, c *rearm.Client) error {
		_, err := rearm.SetRepositoryPropertiesBatch(ctx, c, aBatch())
		return err
	}}
	writeRaw = operation{"Raw SetPropertiesProgrammatic", func(ctx context.Context, c *rearm.Client) error {
		_, err := rearm.Raw(ctx, c, "SetPropertiesProgrammatic", rearm.SetPropertiesProgrammatic_Operation,
			map[string]any{"write": aWrite()})
		return err
	}}
	writeTyped = operation{"typed SetPropertiesProgrammatic", func(ctx context.Context, c *rearm.Client) error {
		_, err := rearm.SetPropertiesProgrammatic(ctx, c, aWrite())
		return err
	}}
	propertyWrites    = []operation{batchRaw, batchTyped, writeRaw, writeTyped}
	rawPropertyWrites = []operation{batchRaw, writeRaw}
)

func aBatch() *rearm.SetRepositoryPropertiesBatchInput {
	complete := true
	uri := "github.com/acme/api"
	return &rearm.SetRepositoryPropertiesBatchInput{
		Entries:  []*rearm.RepositoryPropertiesEntryInput{{VcsUri: uri, Properties: []*rearm.RepositoryPropertyInput{{Key: "team", Value: "a"}}}},
		Complete: &complete,
	}
}

func aWrite() *rearm.SetPropertiesInput {
	uri := "github.com/acme/api"
	return &rearm.SetPropertiesInput{VcsUri: &uri, Properties: []*rearm.RepositoryPropertyInput{{Key: "team", Value: "a"}}}
}

// notJSON is a body that is not JSON; json is one without an errors member.
const (
	notJSON  = "<html>busy</html>"
	noErrors = "{}"
)

func statusErrorOf(t *testing.T, err error) *rearm.StatusError {
	t.Helper()
	var se *rearm.StatusError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v (%T), want a *rearm.StatusError", err, err)
	}
	return se
}

// T-5601: a brief fault of a property write is answered once, at once, with no note.
func TestAPropertyWriteIsSentOnceAfterABriefFault(t *testing.T) {
	for _, code := range []int{500, 502, 503, 504} {
		for _, after := range []string{"", "1", "7"} {
			for _, op := range propertyWrites {
				bubble(t, fmt.Sprintf("%s %d Retry-After %q", op.name, code, after), func(t *testing.T) {
					w := &wire{script: inOrder(map[string][]answer{gql: {{status: code, body: noErrors, header: http.Header{"Retry-After": {after}}}}})}
					start := time.Now()
					err := op.run(context.Background(), setup{name: keyKind}.client(t, w, true))
					if d := time.Since(start); d != 0 {
						t.Errorf("answered after %s, want at once", d)
					}
					if err == nil || !strings.Contains(err.Error(), fmt.Sprint(code)) {
						t.Errorf("error %v, want the status %d", err, code)
					}
					for _, note := range []string{"tried twice", "not retried", "not sent again"} {
						if err != nil && strings.Contains(err.Error(), note) {
							t.Errorf("error %q has the note %q", err, note)
						}
					}
					w.want(t, map[string]int{gql: 1})
				})
			}
		}
	}
}

// T-5602: a 429 of a property write is not tried again and carries its Retry-After, at both places.
func TestARateLimitOfAPropertyWriteCarriesItsRetryAfter(t *testing.T) {
	for _, body := range []string{noErrors, notJSON} {
		for _, op := range rawPropertyWrites {
			bubble(t, op.name+" body "+body, func(t *testing.T) {
				w := &wire{script: inOrder(map[string][]answer{gql: {{status: 429, body: body, header: http.Header{"Retry-After": {"7"}}}}})}
				start := time.Now()
				err := op.run(context.Background(), setup{name: keyKind}.client(t, w, true))
				if d := time.Since(start); d != 0 {
					t.Errorf("answered after %s, want at once", d)
				}
				se := statusErrorOf(t, err)
				if se.StatusCode != 429 || se.RetryAfter != 7*time.Second {
					t.Errorf("StatusCode %d RetryAfter %v, want 429 and 7s", se.StatusCode, se.RetryAfter)
				}
				want := "status 429"
				if body == notJSON {
					want += ": " + notJSON
				}
				endsWith(t, err, want)
				w.want(t, map[string]int{gql: 1})
			})
		}
	}
}

// T-5603: both fields at both places. The note and RetryAfter come from the same answer.
func TestAStatusErrorCarriesTheNoteAndTheRetryAfter(t *testing.T) {
	for _, body := range []string{noErrors, notJSON} {
		tail := ""
		if body == notJSON {
			tail = ": " + notJSON
		}
		bubble(t, "longer wait, body "+body, func(t *testing.T) {
			w := &wire{script: inOrder(map[string][]answer{gql: {{status: 503, body: body, header: http.Header{"Retry-After": {"7"}}}}})}
			err := rawQuery.run(context.Background(), setup{name: keyKind}.client(t, w, true))
			se := statusErrorOf(t, err)
			if se.StatusCode != 503 || se.RetryAfter != 7*time.Second {
				t.Errorf("StatusCode %d RetryAfter %v, want 503 and 7s", se.StatusCode, se.RetryAfter)
			}
			endsWith(t, err, "status 503 (not retried: the server asked for a longer wait)"+tail)
			w.want(t, map[string]int{gql: 1})
		})
		bubble(t, "tried twice, body "+body, func(t *testing.T) {
			w := &wire{script: inOrder(map[string][]answer{gql: {
				{status: 503, body: body},
				{status: 503, body: body, header: http.Header{"Retry-After": {"9"}}},
			}})}
			err := rawQuery.run(context.Background(), setup{name: keyKind}.client(t, w, true))
			se := statusErrorOf(t, err)
			if se.StatusCode != 503 || se.RetryAfter != 9*time.Second {
				t.Errorf("StatusCode %d RetryAfter %v, want 503 and 9s (of the second answer)", se.StatusCode, se.RetryAfter)
			}
			endsWith(t, err, "status 503"+twice+tail)
			w.want(t, map[string]int{gql: 2})
		})
		bubble(t, "WithoutRetry, body "+body, func(t *testing.T) {
			w := &wire{script: inOrder(map[string][]answer{gql: {{status: 503, body: body, header: http.Header{"Retry-After": {"7"}}}}})}
			err := rawQuery.run(context.Background(), setup{name: keyKind}.client(t, w, true, rearm.WithoutRetry()))
			se := statusErrorOf(t, err)
			if se.StatusCode != 503 || se.RetryAfter != 7*time.Second {
				t.Errorf("StatusCode %d RetryAfter %v, want 503 and 7s", se.StatusCode, se.RetryAfter)
			}
			endsWith(t, err, "status 503"+tail)
			w.want(t, map[string]int{gql: 1})
		})
	}
}

// T-5604: a 429 of a query is not tried again either, and carries its Retry-After.
func TestARateLimitOfAQueryCarriesItsRetryAfter(t *testing.T) {
	for _, after := range []struct {
		header string
		want   time.Duration
	}{{"7", 7 * time.Second}, {"120", 120 * time.Second}, {"Wed, 21 Oct 2026 07:28:00 GMT", 0}, {"", 0}} {
		bubble(t, "Retry-After "+after.header, func(t *testing.T) {
			w := &wire{script: inOrder(map[string][]answer{gql: {{status: 429, body: noErrors, header: http.Header{"Retry-After": {after.header}}}}})}
			err := rawQuery.run(context.Background(), setup{name: keyKind}.client(t, w, true))
			se := statusErrorOf(t, err)
			if se.StatusCode != 429 || se.RetryAfter != after.want {
				t.Errorf("StatusCode %d RetryAfter %v, want 429 and %v", se.StatusCode, se.RetryAfter, after.want)
			}
			if strings.Contains(err.Error(), "(") {
				t.Errorf("error %q has a note", err)
			}
			w.want(t, map[string]int{gql: 1})
		})
	}
}
