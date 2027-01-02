package rearm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/parser"
)

// The org-wide property sync operation (task CPROP-16, design CPROP-4 architecture round 5 section
// 3.2 and D18, tests T-401 to T-403): the refreshed schema copy declares the batch mutation with the
// result fields CPROP-2 added, the typed operation puts every input on the wire (an empty properties
// list as []), and StatusError carries the seconds of a Retry-After header.

func cprop16Schema(t *testing.T) *ast.SchemaDocument {
	t.Helper()
	sdl, err := os.ReadFile("schema/programmatic.graphqls")
	if err != nil {
		t.Fatal(err)
	}
	doc, gerr := parser.ParseSchema(&ast.Source{Name: "programmatic.graphqls", Input: string(sdl)})
	if gerr != nil {
		t.Fatal(gerr)
	}
	return doc
}

// cprop16Fields lists name and type of every field of the named definitions (extensions included),
// in declaration order.
func cprop16Fields(t *testing.T, doc *ast.SchemaDocument, name string) [][2]string {
	t.Helper()
	var out [][2]string
	found := false
	for _, list := range []ast.DefinitionList{doc.Definitions, doc.Extensions} {
		for _, d := range list {
			if d.Name != name {
				continue
			}
			found = true
			for _, f := range d.Fields {
				out = append(out, [2]string{f.Name, f.Type.String()})
			}
		}
	}
	if !found {
		t.Fatalf("type %s is not defined in the schema copy", name)
	}
	return out
}

func cprop16Field(t *testing.T, doc *ast.SchemaDocument, typ, name string) *ast.FieldDefinition {
	t.Helper()
	for _, list := range []ast.DefinitionList{doc.Definitions, doc.Extensions} {
		for _, d := range list {
			if d.Name != typ {
				continue
			}
			for _, f := range d.Fields {
				if f.Name == name {
					return f
				}
			}
		}
	}
	t.Fatalf("type %s lacks field %s", typ, name)
	return nil
}

// T-401
func TestSchemaCopyDeclaresSetRepositoryPropertiesBatch(t *testing.T) {
	doc := cprop16Schema(t)

	m := cprop16Field(t, doc, "Mutation", "setRepositoryPropertiesBatch")
	var args [][2]string
	for _, a := range m.Arguments {
		args = append(args, [2]string{a.Name, a.Type.String()})
	}
	if want := [][2]string{{"batch", "SetRepositoryPropertiesBatchInput!"}}; !reflect.DeepEqual(args, want) {
		t.Errorf("setRepositoryPropertiesBatch arguments = %v, want %v", args, want)
	}
	if got := m.Type.String(); got != "SetRepositoryPropertiesBatchResult" {
		t.Errorf("setRepositoryPropertiesBatch type = %s, want SetRepositoryPropertiesBatchResult", got)
	}

	wantResult := [][2]string{
		{"dryRun", "Boolean!"},
		{"outcomes", "[RepositoryPropertiesOutcome!]!"},
		{"unlistedVcsUris", "[String!]!"},
		{"unlistedMore", "Boolean!"},
		{"clearedSets", "Int!"},
		{"organizationSets", "Int!"},
		{"massClearExceeded", "Boolean!"},
	}
	if got := cprop16Fields(t, doc, "SetRepositoryPropertiesBatchResult"); !reflect.DeepEqual(got, wantResult) {
		t.Errorf("SetRepositoryPropertiesBatchResult fields = %v, want %v", got, wantResult)
	}

	if got := cprop16Field(t, doc, "RepositoryPropertiesOutcome", "repositoryUri").Type.String(); got != "String" {
		t.Errorf("RepositoryPropertiesOutcome.repositoryUri type = %s, want String", got)
	}
	if got := cprop16Field(t, doc, "SetRepositoryPropertiesBatchInput", "unlistedAfter").Type.String(); got != "String" {
		t.Errorf("SetRepositoryPropertiesBatchInput.unlistedAfter type = %s, want String", got)
	}

	wantKinds := []RepositoryPropertiesOutcomeKind{"CHANGED", "UNCHANGED", "SKIPPED_NOT_REGISTERED", "REFUSED"}
	if !reflect.DeepEqual(AllRepositoryPropertiesOutcomeKind, wantKinds) {
		t.Errorf("AllRepositoryPropertiesOutcomeKind = %v, want %v", AllRepositoryPropertiesOutcomeKind, wantKinds)
	}
}

// batchRecorder is a fake GraphQL server that records the variables member of each request body
// and answers the next scripted reply.
type batchRecorder struct {
	*httptest.Server
	mu        sync.Mutex
	variables []json.RawMessage
	replies   []batchReply
}

type batchReply struct {
	status int
	header map[string]string
	body   string
}

func newBatchRecorder(t *testing.T, replies ...batchReply) *batchRecorder {
	t.Helper()
	r := &batchRecorder{replies: replies}
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		raw, _ := io.ReadAll(req.Body)
		var env struct {
			Variables json.RawMessage `json:"variables"`
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			t.Errorf("request body is not JSON: %v", err)
		}
		r.mu.Lock()
		r.variables = append(r.variables, env.Variables)
		if len(r.replies) == 0 {
			r.mu.Unlock()
			t.Errorf("unexpected request %d", len(r.variables))
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		next := r.replies[0]
		r.replies = r.replies[1:]
		r.mu.Unlock()
		for k, v := range next.header {
			w.Header().Set(k, v)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(next.status)
		_, _ = io.WriteString(w, next.body)
	}))
	t.Cleanup(r.Close)
	return r
}

func (r *batchRecorder) client(t *testing.T) *Client {
	t.Helper()
	c, err := New(r.URL, "id", "secret", WithoutTokenExchange())
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func cprop16Str(s string) *string { return &s }
func cprop16Bool(b bool) *bool    { return &b }

// cprop16Input is T-402's input; emptyProperties is the second entry's properties slice.
func cprop16Input(emptyProperties []*RepositoryPropertyInput) *SetRepositoryPropertiesBatchInput {
	return &SetRepositoryPropertiesBatchInput{
		Entries: []*RepositoryPropertiesEntryInput{
			{VcsUri: "github.com/a/x", Properties: []*RepositoryPropertyInput{{Key: "k", Value: "v"}, {Key: "k", Value: "w"}}},
			{VcsUri: "github.com/a/y", Properties: emptyProperties},
		},
		ObservedAt:     cprop16Str("2026-12-24T12:00:00.123Z"),
		DryRun:         cprop16Bool(true),
		AllowMassClear: cprop16Bool(false),
		Complete:       cprop16Bool(true),
		UnlistedAfter:  cprop16Str("github.com/a/m"),
	}
}

const cprop16WantVariables = `{"batch":{"entries":[{"vcsUri":"github.com/a/x","properties":[{"key":"k","value":"v"},{"key":"k","value":"w"}]},{"vcsUri":"github.com/a/y","properties":[]}],"observedAt":"2026-12-24T12:00:00.123Z","dryRun":true,"allowMassClear":false,"complete":true,"unlistedAfter":"github.com/a/m"}}`

const cprop16Answer = `{"data":{"setRepositoryPropertiesBatch":{"dryRun":true,` +
	`"outcomes":[{"vcsUri":"github.com/a/x","outcome":"CHANGED","reason":null,"repositoryUri":"https://github.com/a/x"},` +
	`{"vcsUri":"github.com/a/y","outcome":"SKIPPED_NOT_REGISTERED","reason":"no repository","repositoryUri":null}],` +
	`"unlistedVcsUris":["github.com/a/n","github.com/a/z"],"unlistedMore":true,"clearedSets":3,"organizationSets":17,"massClearExceeded":true}}}`

// T-402
func TestSetRepositoryPropertiesBatchWireForm(t *testing.T) {
	srv := newBatchRecorder(t, batchReply{status: http.StatusOK, body: cprop16Answer})
	resp, err := SetRepositoryPropertiesBatch(context.Background(), srv.client(t), cprop16Input([]*RepositoryPropertyInput{}))
	if err != nil {
		t.Fatal(err)
	}
	if len(srv.variables) != 1 {
		t.Fatalf("requests = %d, want 1", len(srv.variables))
	}
	if got := string(srv.variables[0]); got != cprop16WantVariables {
		t.Errorf("variables =\n%s\nwant\n%s", got, cprop16WantVariables)
	}

	want := &SetRepositoryPropertiesBatchResponse{
		SetRepositoryPropertiesBatch: &SetRepositoryPropertiesBatchSetRepositoryPropertiesBatchSetRepositoryPropertiesBatchResult{
			DryRun: true,
			Outcomes: []*SetRepositoryPropertiesBatchSetRepositoryPropertiesBatchSetRepositoryPropertiesBatchResultOutcomesRepositoryPropertiesOutcome{
				{VcsUri: "github.com/a/x", Outcome: RepositoryPropertiesOutcomeKindChanged, RepositoryUri: cprop16Str("https://github.com/a/x")},
				{VcsUri: "github.com/a/y", Outcome: RepositoryPropertiesOutcomeKindSkippedNotRegistered, Reason: cprop16Str("no repository")},
			},
			UnlistedVcsUris:   []string{"github.com/a/n", "github.com/a/z"},
			UnlistedMore:      true,
			ClearedSets:       3,
			OrganizationSets:  17,
			MassClearExceeded: true,
		},
	}
	if !reflect.DeepEqual(resp, want) {
		g, _ := json.Marshal(resp)
		w, _ := json.Marshal(want)
		t.Errorf("answer =\n%s\nwant\n%s", g, w)
	}
}

// T-402, one-field cell: the same input with the second entry's properties nil goes out as null,
// and the compare of the passing cell refuses it.
func TestSetRepositoryPropertiesBatchNilPropertiesFailsTheCompare(t *testing.T) {
	srv := newBatchRecorder(t, batchReply{status: http.StatusOK, body: cprop16Answer})
	if _, err := SetRepositoryPropertiesBatch(context.Background(), srv.client(t), cprop16Input(nil)); err != nil {
		t.Fatal(err)
	}
	got := string(srv.variables[0])
	if got == cprop16WantVariables {
		t.Fatal("variables with properties null equal the expected wire form")
	}
	if !bytes.Contains(srv.variables[0], []byte(`{"vcsUri":"github.com/a/y","properties":null}`)) {
		t.Errorf("variables = %s, want the second entry's properties as null", got)
	}
}

// An empty entries list (the listing pass) goes out as [], not left out.
func TestSetRepositoryPropertiesBatchEmptyEntriesOnTheWire(t *testing.T) {
	srv := newBatchRecorder(t, batchReply{status: http.StatusOK, body: cprop16Answer})
	in := &SetRepositoryPropertiesBatchInput{Entries: []*RepositoryPropertiesEntryInput{}, Complete: cprop16Bool(true)}
	if _, err := SetRepositoryPropertiesBatch(context.Background(), srv.client(t), in); err != nil {
		t.Fatal(err)
	}
	want := `{"batch":{"entries":[],"observedAt":null,"dryRun":null,"allowMassClear":null,"complete":true,"unlistedAfter":null}}`
	if got := string(srv.variables[0]); got != want {
		t.Errorf("variables =\n%s\nwant\n%s", got, want)
	}
}

// T-403
func TestStatusErrorRetryAfter(t *testing.T) {
	gqlErrors := `{"errors":[{"message":"slow down"}]}`
	srv := newBatchRecorder(t,
		batchReply{status: http.StatusTooManyRequests, header: map[string]string{"Retry-After": "7"}, body: `{}`},
		batchReply{status: http.StatusTooManyRequests, header: map[string]string{"Retry-After": "Wed, 21 Oct 2026 07:28:00 GMT"}, body: `{}`},
		batchReply{status: http.StatusTooManyRequests, body: `{}`},
		batchReply{status: http.StatusServiceUnavailable, header: map[string]string{"Retry-After": "2"}, body: `<html>busy</html>`},
		batchReply{status: http.StatusTooManyRequests, header: map[string]string{"Retry-After": "5"}, body: gqlErrors},
	)
	c := srv.client(t)
	send := func() error {
		_, err := Raw(context.Background(), c, "SetRepositoryPropertiesBatch", SetRepositoryPropertiesBatch_Operation,
			map[string]any{"batch": cprop16Input([]*RepositoryPropertyInput{})})
		return err
	}
	for i, want := range []struct {
		status int
		after  time.Duration
	}{
		{429, 7 * time.Second},
		{429, 0},
		{429, 0},
		{503, 2 * time.Second},
	} {
		err := send()
		var se *StatusError
		if !errors.As(err, &se) {
			t.Fatalf("reply %d: err = %v (%T), want *StatusError", i+1, err, err)
		}
		if se.StatusCode != want.status || se.RetryAfter != want.after {
			t.Errorf("reply %d: StatusCode %d RetryAfter %v, want %d and %v", i+1, se.StatusCode, se.RetryAfter, want.status, want.after)
		}
	}
	err := send()
	var se *StatusError
	if errors.As(err, &se) {
		t.Fatalf("reply 5: err is a *StatusError (%v), want GraphQLErrors", err)
	}
	var ge GraphQLErrors
	if !errors.As(err, &ge) || !reflect.DeepEqual(ge, GraphQLErrors{{Message: "slow down"}}) {
		t.Errorf("reply 5: err = %#v, want GraphQLErrors [slow down]", err)
	}
}

// Only a non-negative integer of seconds counts; anything else reads as absent.
func TestRetryAfterOf(t *testing.T) {
	for _, c := range []struct {
		value string
		want  time.Duration
	}{
		{"", 0},
		{"0", 0},
		{"7", 7 * time.Second},
		{" 120 ", 120 * time.Second},
		{"-1", 0},
		{"1.5", 0},
		{"7s", 0},
		{"Wed, 21 Oct 2026 07:28:00 GMT", 0},
		{"99999999999999999999", 0},
		{"9223372036854775807", 0},
	} {
		h := http.Header{}
		if c.value != "" {
			h.Set("Retry-After", c.value)
		}
		if got := retryAfterOf(h); got != c.want {
			t.Errorf("retryAfterOf(%q) = %v, want %v", c.value, got, c.want)
		}
	}
}
