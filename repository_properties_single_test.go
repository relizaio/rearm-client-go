package rearm

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

// The per-repository property write (task CPROP-20, design CPROP-10 architecture round 4 section
// 3.2 and D1, tests T-1001 to T-1003): the refreshed schema copy declares setPropertiesProgrammatic
// with an input that has no source, the typed operation puts every input field on the wire (an empty
// properties list as []), and the generated input type has no field for a source.

// T-1001
func TestSchemaCopyDeclaresSetPropertiesProgrammatic(t *testing.T) {
	doc := cprop16Schema(t)

	m := cprop16Field(t, doc, "Mutation", "setPropertiesProgrammatic")
	var args [][2]string
	for _, a := range m.Arguments {
		args = append(args, [2]string{a.Name, a.Type.String()})
	}
	if want := [][2]string{{"write", "SetPropertiesInput!"}}; !reflect.DeepEqual(args, want) {
		t.Errorf("setPropertiesProgrammatic arguments = %v, want %v", args, want)
	}
	if got := m.Type.String(); got != "SetPropertiesResult" {
		t.Errorf("setPropertiesProgrammatic type = %s, want SetPropertiesResult", got)
	}

	wantInput := [][2]string{
		{"vcsUri", "String"},
		{"component", "ID"},
		{"properties", "[RepositoryPropertyInput!]!"},
		{"observedAt", "DateTime"},
		{"allowEmpty", "Boolean"},
	}
	if got := cprop16Fields(t, doc, "SetPropertiesInput"); !reflect.DeepEqual(got, wantInput) {
		t.Errorf("SetPropertiesInput fields = %v, want %v", got, wantInput)
	}

	wantResult := [][2]string{
		{"outcome", "RepositoryPropertiesOutcomeKind!"},
		{"source", "PropertySource!"},
		{"repositoryUri", "String!"},
	}
	if got := cprop16Fields(t, doc, "SetPropertiesResult"); !reflect.DeepEqual(got, wantResult) {
		t.Errorf("SetPropertiesResult fields = %v, want %v", got, wantResult)
	}

	wantSources := []PropertySource{"ORG_SYNC", "CI_KEY", "CI_FEDERATED"}
	if !reflect.DeepEqual(AllPropertySource, wantSources) {
		t.Errorf("AllPropertySource = %v, want %v", AllPropertySource, wantSources)
	}
}

func cprop20Input(vcsUri, component *string, properties []*RepositoryPropertyInput, observedAt *string, allowEmpty *bool) *SetPropertiesInput {
	return &SetPropertiesInput{
		VcsUri:     vcsUri,
		Component:  component,
		Properties: properties,
		ObservedAt: observedAt,
		AllowEmpty: allowEmpty,
	}
}

const cprop20Answer = `{"data":{"setPropertiesProgrammatic":{"outcome":"CHANGED","source":"CI_KEY","repositoryUri":"github.com/acme/api"}}}`

const (
	cprop20WantA = `{"write":{"vcsUri":"https://github.com/acme/api","component":null,"properties":[{"key":"team","value":"core"},{"key":"note","value":"a,b"}],"observedAt":"2026-12-26T12:00:00.123Z","allowEmpty":null}}`
	cprop20WantB = `{"write":{"vcsUri":null,"component":"0b8f5c2e-1d2a-4c3b-9e4f-5a6b7c8d9e0f","properties":[],"observedAt":null,"allowEmpty":true}}`
)

func cprop20CellA() *SetPropertiesInput {
	return cprop20Input(cprop16Str("https://github.com/acme/api"), nil,
		[]*RepositoryPropertyInput{{Key: "team", Value: "core"}, {Key: "note", Value: "a,b"}},
		cprop16Str("2026-12-26T12:00:00.123Z"), nil)
}

func cprop20CellB(properties []*RepositoryPropertyInput) *SetPropertiesInput {
	return cprop20Input(nil, cprop16Str("0b8f5c2e-1d2a-4c3b-9e4f-5a6b7c8d9e0f"), properties, nil, cprop16Bool(true))
}

// T-1002, cells a and b.
func TestSetPropertiesProgrammaticWireForm(t *testing.T) {
	want := &SetPropertiesProgrammaticResponse{
		SetPropertiesProgrammatic: &SetPropertiesProgrammaticSetPropertiesProgrammaticSetPropertiesResult{
			Outcome:       RepositoryPropertiesOutcomeKindChanged,
			Source:        PropertySourceCiKey,
			RepositoryUri: "github.com/acme/api",
		},
	}
	cells := []struct {
		name  string
		input *SetPropertiesInput
		want  string
	}{
		{"a", cprop20CellA(), cprop20WantA},
		{"b", cprop20CellB([]*RepositoryPropertyInput{}), cprop20WantB},
	}
	for _, cell := range cells {
		t.Run(cell.name, func(t *testing.T) {
			srv := newBatchRecorder(t, batchReply{status: http.StatusOK, body: cprop20Answer})
			resp, err := SetPropertiesProgrammatic(context.Background(), srv.client(t), cell.input)
			if err != nil {
				t.Fatal(err)
			}
			if len(srv.variables) != 1 {
				t.Fatalf("requests = %d, want 1", len(srv.variables))
			}
			if got := string(srv.variables[0]); got != cell.want {
				t.Errorf("variables =\n%s\nwant\n%s", got, cell.want)
			}
			if !reflect.DeepEqual(resp, want) {
				g, _ := json.Marshal(resp)
				w, _ := json.Marshal(want)
				t.Errorf("answer =\n%s\nwant\n%s", g, w)
			}
		})
	}
}

// T-1002, one-field cell: cell b with properties nil goes out as null, and the compare of the
// passing cell refuses it.
func TestSetPropertiesProgrammaticNilPropertiesFailsTheCompare(t *testing.T) {
	srv := newBatchRecorder(t, batchReply{status: http.StatusOK, body: cprop20Answer})
	if _, err := SetPropertiesProgrammatic(context.Background(), srv.client(t), cprop20CellB(nil)); err != nil {
		t.Fatal(err)
	}
	got := string(srv.variables[0])
	if got == cprop20WantB {
		t.Fatal("variables with properties null equal the expected wire form")
	}
	if !bytes.Contains(srv.variables[0], []byte(`"properties":null`)) {
		t.Errorf("variables = %s, want properties as null", got)
	}
}

// The operation constant the CLI sends through Raw (D12) selects exactly the three result fields
// and the answer decodes into the generated response type.
func TestSetPropertiesProgrammaticThroughRaw(t *testing.T) {
	srv := newBatchRecorder(t, batchReply{status: http.StatusOK, body: cprop20Answer})
	vars := map[string]interface{}{"write": cprop20CellA()}
	data, err := Raw(context.Background(), srv.client(t), "SetPropertiesProgrammatic", SetPropertiesProgrammatic_Operation, vars)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(srv.variables[0]); got != cprop20WantA {
		t.Errorf("variables =\n%s\nwant\n%s", got, cprop20WantA)
	}
	var resp SetPropertiesProgrammaticResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		t.Fatal(err)
	}
	want := SetPropertiesProgrammaticSetPropertiesProgrammaticSetPropertiesResult{
		Outcome:       RepositoryPropertiesOutcomeKindChanged,
		Source:        PropertySourceCiKey,
		RepositoryUri: "github.com/acme/api",
	}
	if resp.SetPropertiesProgrammatic == nil || !reflect.DeepEqual(*resp.SetPropertiesProgrammatic, want) {
		t.Errorf("answer = %+v, want %+v", resp.SetPropertiesProgrammatic, want)
	}
	if strings.Contains(SetPropertiesProgrammatic_Operation, "source:") {
		t.Errorf("operation sends a source argument:\n%s", SetPropertiesProgrammatic_Operation)
	}
}

// T-1003
func TestSetPropertiesInputHasNoSource(t *testing.T) {
	typ := reflect.TypeOf(SetPropertiesInput{})
	var names []string
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		names = append(names, f.Name)
		if strings.EqualFold(f.Name, "source") || strings.Contains(strings.ToLower(string(f.Tag)), "source") {
			t.Errorf("SetPropertiesInput field %s (tag %q) names a source", f.Name, f.Tag)
		}
	}
	if want := []string{"VcsUri", "Component", "Properties", "ObservedAt", "AllowEmpty"}; !reflect.DeepEqual(names, want) {
		t.Errorf("SetPropertiesInput fields = %v, want %v", names, want)
	}
}
